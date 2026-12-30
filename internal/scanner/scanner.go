package scanner

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const DefaultMaxFiles = 5000

// Options controls how Scan traverses a target directory.
type Options struct {
	Recursive     bool
	IncludeHidden bool
	MaxFiles      int
}

// FileEntry holds metadata for a single eligible file.
type FileEntry struct {
	RelPath   string    `json:"rel_path"`
	Name      string    `json:"name"`
	Ext       string    `json:"ext"`
	SizeBytes int64     `json:"size_bytes"`
	ModTime   time.Time `json:"mod_time"`
}

// SkippedEntry records an item intentionally excluded during scanning.
type SkippedEntry struct {
	RelPath string `json:"rel_path"`
	Reason  string `json:"reason"`
}

// ScanResult contains the scanned files, existing reusable directories (with depth 1–2 profiles),
// detected naming convention, exact duplicate copies, and skipped items for a root directory.
type ScanResult struct {
	Root                string               `json:"root"`
	Entries             []FileEntry          `json:"entries"`
	ExistingDirs        []string             `json:"existing_dirs"`
	ExistingDirProfiles []ExistingDirProfile `json:"existing_dir_profiles,omitempty"`
	ExistingConvention  *NamingConvention    `json:"existing_convention,omitempty"`
	Duplicates          map[string]string    `json:"duplicates,omitempty"` // dupRelPath -> canonical original RelPath
	Skipped             []SkippedEntry       `json:"skipped"`
}

// TooManyFilesError is returned when eligible files exceed the configured safety cap.
type TooManyFilesError struct {
	Count int
	Limit int
}

func (e *TooManyFilesError) Error() string {
	return fmt.Sprintf("directory has %d eligible files, exceeding safety limit %d (use --max-files to override or target a subfolder)", e.Count, e.Limit)
}

var protectedExactNames = map[string]struct{}{
	".git":      {},
	".hg":       {},
	".svn":      {},
	".ds_store": {},
	"thumbs.db": {},
}

var macOSBundleExts = map[string]struct{}{
	".app":           {},
	".pkg":           {},
	".bundle":        {},
	".framework":     {},
	".xcodeproj":     {},
	".xcworkspace":   {},
	".photoslibrary": {},
	".kext":          {},
	".plugin":        {},
}

// IsProtectedName reports whether name is a system/VCS entry that must always be excluded.
func IsProtectedName(name string) bool {
	_, ok := protectedExactNames[strings.ToLower(name)]
	return ok
}

// IsMacOSBundle reports whether name has a macOS package bundle extension.
func IsMacOSBundle(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	_, ok := macOSBundleExts[ext]
	return ok
}

// Scan inspects root and extracts file metadata while excluding protected entries,
// symlinks, hidden entries (by default), and macOS package bundles.
func Scan(root string, opts Options) (*ScanResult, error) {
	if root == "" {
		root = "."
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve root path: %w", err)
	}
	absRoot = filepath.Clean(absRoot)

	info, err := os.Lstat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("stat root directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("target path is not a directory: %s", absRoot)
	}

	maxFiles := opts.MaxFiles
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFiles
	}

	res := &ScanResult{
		Root:         absRoot,
		Entries:      []FileEntry{},
		ExistingDirs: []string{},
		Skipped:      []SkippedEntry{},
	}

	if !opts.Recursive {
		if err := scanFlat(absRoot, opts, res); err != nil {
			return nil, err
		}
	} else {
		if err := scanRecursive(absRoot, opts, res); err != nil {
			return nil, err
		}
	}

	sort.Slice(res.Entries, func(i, j int) bool {
		return res.Entries[i].RelPath < res.Entries[j].RelPath
	})
	sort.Strings(res.ExistingDirs)
	sort.Slice(res.Skipped, func(i, j int) bool {
		return res.Skipped[i].RelPath < res.Skipped[j].RelPath
	})

	profileExistingDirs(absRoot, res)
	detectExactDuplicates(absRoot, res)

	if len(res.Entries) > maxFiles {
		return nil, &TooManyFilesError{Count: len(res.Entries), Limit: maxFiles}
	}

	return res, nil
}

func scanFlat(absRoot string, opts Options, res *ScanResult) error {
	dirEntries, err := os.ReadDir(absRoot)
	if err != nil {
		return fmt.Errorf("read directory: %w", err)
	}

	for _, d := range dirEntries {
		name := d.Name()
		typ := d.Type()

		if typ&fs.ModeSymlink != 0 {
			res.Skipped = append(res.Skipped, SkippedEntry{RelPath: name, Reason: "symlink"})
			continue
		}
		if IsProtectedName(name) {
			res.Skipped = append(res.Skipped, SkippedEntry{RelPath: name, Reason: "protected"})
			continue
		}
		if strings.HasPrefix(name, ".") && !opts.IncludeHidden {
			res.Skipped = append(res.Skipped, SkippedEntry{RelPath: name, Reason: "hidden"})
			continue
		}

		if d.IsDir() {
			if IsMacOSBundle(name) {
				res.Skipped = append(res.Skipped, SkippedEntry{RelPath: name, Reason: "bundle"})
				continue
			}
			res.ExistingDirs = append(res.ExistingDirs, name)
			continue
		}

		if !typ.IsRegular() {
			res.Skipped = append(res.Skipped, SkippedEntry{RelPath: name, Reason: "non_regular"})
			continue
		}

		fi, err := d.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", name, err)
		}
		res.Entries = append(res.Entries, FileEntry{
			RelPath:   name,
			Name:      name,
			Ext:       strings.ToLower(filepath.Ext(name)),
			SizeBytes: fi.Size(),
			ModTime:   fi.ModTime().UTC(),
		})
	}
	return nil
}

func scanRecursive(absRoot string, opts Options, res *ScanResult) error {
	return filepath.WalkDir(absRoot, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if fullPath == absRoot {
			return nil
		}

		relOS, err := filepath.Rel(absRoot, fullPath)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(relOS)
		name := d.Name()
		typ := d.Type()

		if typ&fs.ModeSymlink != 0 {
			res.Skipped = append(res.Skipped, SkippedEntry{RelPath: relSlash, Reason: "symlink"})
			return nil
		}
		if IsProtectedName(name) {
			res.Skipped = append(res.Skipped, SkippedEntry{RelPath: relSlash, Reason: "protected"})
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") && !opts.IncludeHidden {
			res.Skipped = append(res.Skipped, SkippedEntry{RelPath: relSlash, Reason: "hidden"})
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if d.IsDir() {
			if IsMacOSBundle(name) {
				res.Skipped = append(res.Skipped, SkippedEntry{RelPath: relSlash, Reason: "bundle"})
				return filepath.SkipDir
			}
			if !strings.Contains(relSlash, "/") {
				res.ExistingDirs = append(res.ExistingDirs, relSlash)
			}
			return nil
		}

		if !typ.IsRegular() {
			res.Skipped = append(res.Skipped, SkippedEntry{RelPath: relSlash, Reason: "non_regular"})
			return nil
		}

		fi, err := d.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", relSlash, err)
		}
		res.Entries = append(res.Entries, FileEntry{
			RelPath:   relSlash,
			Name:      name,
			Ext:       strings.ToLower(filepath.Ext(name)),
			SizeBytes: fi.Size(),
			ModTime:   fi.ModTime().UTC(),
		})
		return nil
	})
}
