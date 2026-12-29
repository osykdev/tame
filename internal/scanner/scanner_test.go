package scanner

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func mustWriteFile(t *testing.T, path string, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestScanFlatDefaultsAndExclusions(t *testing.T) {
	root := t.TempDir()

	// Eligible direct files
	mustWriteFile(t, filepath.Join(root, "invoice.PDF"), "pdf")
	mustWriteFile(t, filepath.Join(root, "notes.md"), "hello")

	// Existing reusable folder with a nested file (must not be scanned in flat mode)
	mustWriteFile(t, filepath.Join(root, "docs", "nested.txt"), "nested")

	// Protected entries
	mustWriteFile(t, filepath.Join(root, ".DS_Store"), "ds")
	mustWriteFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main")

	// Hidden file
	mustWriteFile(t, filepath.Join(root, ".env"), "SECRET=1")

	// macOS bundle directory (must be excluded from Entries AND ExistingDirs)
	mustWriteFile(t, filepath.Join(root, "MyApp.app", "Contents", "Info.plist"), "plist")
	mustWriteFile(t, filepath.Join(root, "Project.xcodeproj", "project.pbxproj"), "pbx")

	// Symlink (must be skipped)
	if err := os.Symlink(filepath.Join(root, "notes.md"), filepath.Join(root, "notes-link.md")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	res, err := Scan(root, Options{})
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}

	if len(res.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d: %+v", len(res.Entries), res.Entries)
	}
	if res.Entries[0].RelPath != "invoice.PDF" || res.Entries[0].Ext != ".pdf" {
		t.Errorf("unexpected entry 0: %+v", res.Entries[0])
	}
	if res.Entries[1].RelPath != "notes.md" || res.Entries[1].Ext != ".md" {
		t.Errorf("unexpected entry 1: %+v", res.Entries[1])
	}

	if len(res.ExistingDirs) != 1 || res.ExistingDirs[0] != "docs" {
		t.Errorf("expected ExistingDirs=[docs], got %+v", res.ExistingDirs)
	}

	skippedMap := map[string]string{}
	for _, s := range res.Skipped {
		skippedMap[s.RelPath] = s.Reason
	}
	wantSkipped := map[string]string{
		".DS_Store":         "protected",
		".git":              "protected",
		".env":              "hidden",
		"MyApp.app":         "bundle",
		"Project.xcodeproj": "bundle",
		"notes-link.md":     "symlink",
	}
	for k, want := range wantSkipped {
		if got := skippedMap[k]; got != want {
			t.Errorf("skipped[%s] = %q, want %q", k, got, want)
		}
	}
}

func TestScanIncludeHiddenStillProtectsGitAndDSStore(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, ".env"), "A=1")
	mustWriteFile(t, filepath.Join(root, ".DS_Store"), "ds")
	mustWriteFile(t, filepath.Join(root, ".git", "HEAD"), "head")

	res, err := Scan(root, Options{IncludeHidden: true})
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].RelPath != ".env" {
		t.Fatalf("expected only .env, got %+v", res.Entries)
	}
}

func TestScanRecursiveSkipsBundlesAndProtectedDirs(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "top.txt"), "1")
	mustWriteFile(t, filepath.Join(root, "sub", "deep.txt"), "2")
	mustWriteFile(t, filepath.Join(root, "Demo.app", "Contents", "MacOS", "bin"), "3")
	mustWriteFile(t, filepath.Join(root, ".git", "config"), "4")

	res, err := Scan(root, Options{Recursive: true})
	if err != nil {
		t.Fatalf("Scan recursive failed: %v", err)
	}
	if len(res.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %+v", res.Entries)
	}
	if res.Entries[0].RelPath != "sub/deep.txt" || res.Entries[1].RelPath != "top.txt" {
		t.Errorf("unexpected recursive entries: %+v", res.Entries)
	}
	if len(res.ExistingDirs) != 1 || res.ExistingDirs[0] != "sub" {
		t.Errorf("expected ExistingDirs=[sub], got %+v", res.ExistingDirs)
	}
}

func TestScanMaxFilesHardAbort(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "a.txt"), "1")
	mustWriteFile(t, filepath.Join(root, "b.txt"), "2")
	mustWriteFile(t, filepath.Join(root, "c.txt"), "3")

	_, err := Scan(root, Options{MaxFiles: 2})
	if err == nil {
		t.Fatal("expected TooManyFilesError, got nil")
	}
	var tooMany *TooManyFilesError
	if !errors.As(err, &tooMany) {
		t.Fatalf("expected *TooManyFilesError, got %T: %v", err, err)
	}
	if tooMany.Count != 3 || tooMany.Limit != 2 {
		t.Errorf("got count=%d limit=%d, want 3/2", tooMany.Count, tooMany.Limit)
	}
}
