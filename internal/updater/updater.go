package updater

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultRepo             = "osykdev/tame"
	DefaultHomebrewFormula  = "osykdev/tap/tame"
	DefaultLatestReleaseURL = "https://github.com/osykdev/tame/releases/latest"
	DefaultDownloadBaseURL  = "https://github.com/osykdev/tame/releases/download"
	CacheTTL                = 24 * time.Hour
)

// InstallMethod identifies how tame was installed on the host.
type InstallMethod string

const (
	MethodHomebrew InstallMethod = "homebrew"
	MethodBinary   InstallMethod = "binary"
	MethodDev      InstallMethod = "dev"
)

// CheckResult summarizes a version comparison against the latest GitHub release.
type CheckResult struct {
	CurrentVersion  string    `json:"current_version"`
	LatestVersion   string    `json:"latest_version"`
	UpdateAvailable bool      `json:"update_available"`
	CheckedAt       time.Time `json:"checked_at"`
	FromCache       bool      `json:"from_cache,omitempty"`
}

// CheckOptions configures CheckForUpdate.
type CheckOptions struct {
	CachePath        string
	LatestReleaseURL string
	UseCache         bool // Opt-in 24h local cache; false (default) performs a live 302 redirect check.
	BypassCache      bool
	ForceDevCheck    bool
	IgnoreOptOut     bool
	HTTPClient       *http.Client
	Now              func() time.Time
}

// UpdateOptions configures PerformUpdate.
type UpdateOptions struct {
	CheckOptions
	DownloadBaseURL string
	ExecPath        string
	GOOS            string
	GOARCH          string
	Force           bool
	Stdout          io.Writer
	Stderr          io.Writer
	RunBrewUpgrade  func(ctx context.Context, stdout, stderr io.Writer) error
}

// UpdateOutcome describes the completed update action.
type UpdateOutcome struct {
	Method          InstallMethod
	PreviousVersion string
	NewVersion      string
	AlreadyUpToDate bool
}

type cachedCheck struct {
	LatestVersion string    `json:"latest_version"`
	CheckedAt     time.Time `json:"checked_at"`
}

// DefaultCachePath returns the XDG state file path for update check caching.
func DefaultCachePath() (string, error) {
	if stateHome := os.Getenv("XDG_STATE_HOME"); stateHome != "" {
		return filepath.Join(stateHome, "tame", "update_check.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "tame", "update_check.json"), nil
}

// NormalizeVersion strips a leading "v" and surrounding whitespace.
func NormalizeVersion(v string) string {
	return strings.TrimPrefix(strings.TrimSpace(v), "v")
}

// CompareSemver compares two semantic versions (major.minor.patch, optional leading 'v').
// Returns -1 if a < b, 0 if equal, +1 if a > b. Non-semver strings (e.g. "dev") return 0.
func CompareSemver(a, b string) int {
	pa, okA := parseSemver(a)
	pb, okB := parseSemver(b)
	if !okA || !okB {
		return 0
	}
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1
		}
		if pa[i] > pb[i] {
			return 1
		}
	}
	return 0
}

func parseSemver(raw string) ([3]int, bool) {
	var out [3]int
	s := NormalizeVersion(raw)
	if s == "" {
		return out, false
	}
	// Strip prerelease/build metadata (e.g. "0.1.2-rc1+abc").
	if idx := strings.IndexAny(s, "-+"); idx >= 0 {
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// IsDisabledByEnv reports whether automatic update checks are opted out via TAME_NO_UPDATE_CHECK.
func IsDisabledByEnv() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("TAME_NO_UPDATE_CHECK")))
	return v == "1" || v == "true" || v == "yes"
}

// FetchLatestVersion resolves the latest release tag via GitHub's /releases/latest 302 redirect
// (avoiding GitHub REST API rate limits), with JSON fallback if a 200 JSON payload is returned.
func FetchLatestVersion(ctx context.Context, latestURL string, client *http.Client) (string, error) {
	if latestURL == "" {
		latestURL = DefaultLatestReleaseURL
	}
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}

	// Copy client with CheckRedirect returning ErrUseLastResponse so we read Location directly.
	noRedirectClient := *client
	noRedirectClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestURL, nil)
	if err != nil {
		return "", fmt.Errorf("create release check request: %w", err)
	}
	req.Header.Set("User-Agent", "tame-cli-updater")

	resp, err := noRedirectClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch latest release: %w", err)
	}
	defer resp.Body.Close()

	// Expected fast path: 301/302 redirect to .../releases/tag/vX.Y.Z
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		tag := strings.TrimSpace(path.Base(loc))
		ver := NormalizeVersion(tag)
		if _, ok := parseSemver(ver); !ok {
			return "", fmt.Errorf("unexpected release redirect location %q", loc)
		}
		return ver, nil
	}

	// Fallback: 200 JSON response (e.g. GitHub API or test mock).
	if resp.StatusCode == http.StatusOK {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return "", err
		}
		var payload struct {
			TagName string `json:"tag_name"`
		}
		if json.Unmarshal(body, &payload) == nil && payload.TagName != "" {
			ver := NormalizeVersion(payload.TagName)
			if _, ok := parseSemver(ver); ok {
				return ver, nil
			}
		}
	}

	return "", fmt.Errorf("unexpected HTTP %d from %s", resp.StatusCode, latestURL)
}

// CheckForUpdate checks whether a newer release of tame exists, using a 24h local cache by default.
func CheckForUpdate(ctx context.Context, currentVersion string, opts CheckOptions) (*CheckResult, error) {
	cur := NormalizeVersion(currentVersion)
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	res := &CheckResult{
		CurrentVersion: cur,
		CheckedAt:      now,
	}

	if !opts.IgnoreOptOut && IsDisabledByEnv() {
		return res, nil
	}
	if !opts.ForceDevCheck {
		if _, ok := parseSemver(cur); !ok {
			// Dev/untagged build: skip passive update checks.
			return res, nil
		}
	}

	cachePath := opts.CachePath
	if opts.UseCache && cachePath == "" {
		if p, err := DefaultCachePath(); err == nil {
			cachePath = p
		}
	}

	if opts.UseCache && !opts.BypassCache && cachePath != "" {
		if cached, ok := loadCache(cachePath); ok && now.Sub(cached.CheckedAt) < CacheTTL {
			res.LatestVersion = cached.LatestVersion
			res.CheckedAt = cached.CheckedAt
			res.FromCache = true
			res.UpdateAvailable = CompareSemver(cur, cached.LatestVersion) < 0
			return res, nil
		}
	}

	latest, err := FetchLatestVersion(ctx, opts.LatestReleaseURL, opts.HTTPClient)
	if err != nil {
		return nil, err
	}

	if opts.UseCache && cachePath != "" {
		_ = saveCache(cachePath, cachedCheck{LatestVersion: latest, CheckedAt: now})
	}

	res.LatestVersion = latest
	res.UpdateAvailable = CompareSemver(cur, latest) < 0
	return res, nil
}

// DetectInstallMethod inspects the executable real path and build version.
func DetectInstallMethod(execPath string, currentVersion string) InstallMethod {
	resolved := execPath
	if resolved != "" {
		if realPath, err := filepath.EvalSymlinks(resolved); err == nil {
			resolved = realPath
		}
	}
	slashed := filepath.ToSlash(resolved)
	if strings.Contains(slashed, "/Cellar/tame/") || strings.Contains(slashed, "/homebrew/Cellar/tame/") {
		return MethodHomebrew
	}
	if _, ok := parseSemver(currentVersion); !ok {
		return MethodDev
	}
	return MethodBinary
}

// PerformUpdate checks for a newer version and upgrades tame according to its install method.
func PerformUpdate(ctx context.Context, currentVersion string, opts UpdateOptions) (*UpdateOutcome, error) {
	checkOpts := opts.CheckOptions
	checkOpts.BypassCache = true
	checkOpts.ForceDevCheck = true
	checkOpts.IgnoreOptOut = true

	checkRes, err := CheckForUpdate(ctx, currentVersion, checkOpts)
	if err != nil {
		return nil, err
	}

	execPath := opts.ExecPath
	if execPath == "" {
		if p, err := os.Executable(); err == nil {
			execPath = p
		}
	}
	method := DetectInstallMethod(execPath, currentVersion)

	if !opts.Force && !checkRes.UpdateAvailable && method != MethodDev {
		return &UpdateOutcome{
			Method:          method,
			PreviousVersion: NormalizeVersion(currentVersion),
			NewVersion:      checkRes.LatestVersion,
			AlreadyUpToDate: true,
		}, nil
	}

	switch method {
	case MethodHomebrew:
		runner := opts.RunBrewUpgrade
		if runner == nil {
			runner = defaultBrewUpgrade
		}
		if err := runner(ctx, opts.Stdout, opts.Stderr); err != nil {
			return nil, fmt.Errorf("homebrew upgrade failed: %w", err)
		}
		return &UpdateOutcome{
			Method:          MethodHomebrew,
			PreviousVersion: NormalizeVersion(currentVersion),
			NewVersion:      checkRes.LatestVersion,
		}, nil

	case MethodDev:
		if !opts.Force {
			return nil, fmt.Errorf("development build (%s) cannot be self-updated (latest release: v%s); install via 'brew upgrade tame' or 'go install github.com/osykdev/tame/cmd/tame@latest'", currentVersion, checkRes.LatestVersion)
		}
		fallthrough

	case MethodBinary:
		if err := SelfUpdateBinary(ctx, checkRes.LatestVersion, execPath, opts); err != nil {
			return nil, err
		}
		return &UpdateOutcome{
			Method:          MethodBinary,
			PreviousVersion: NormalizeVersion(currentVersion),
			NewVersion:      checkRes.LatestVersion,
		}, nil
	}

	return nil, errors.New("unsupported install method")
}

func defaultBrewUpgrade(ctx context.Context, _, _ io.Writer) error {
	// Capture Homebrew output so normal upgrades stay quiet behind tame's inline spinner;
	// surface the last few lines only if a command fails.
	var out bytes.Buffer
	env := append(os.Environ(), "HOMEBREW_NO_ENV_HINTS=1")

	updateCmd := exec.CommandContext(ctx, "brew", "update")
	updateCmd.Env = env
	updateCmd.Stdout = &out
	updateCmd.Stderr = &out
	if err := updateCmd.Run(); err != nil {
		return fmt.Errorf("brew update: %w%s", err, formatCmdFailureTail(out.String()))
	}

	out.Reset()
	upgradeCmd := exec.CommandContext(ctx, "brew", "upgrade", DefaultHomebrewFormula)
	upgradeCmd.Env = env
	upgradeCmd.Stdout = &out
	upgradeCmd.Stderr = &out
	if err := upgradeCmd.Run(); err != nil {
		return fmt.Errorf("brew upgrade: %w%s", err, formatCmdFailureTail(out.String()))
	}
	return nil
}

func formatCmdFailureTail(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	return "\n" + strings.Join(lines, "\n")
}

// SelfUpdateBinary downloads the release tarball + checksums.txt, verifies SHA-256,
// extracts the tame binary, and atomically replaces execPath.
func SelfUpdateBinary(ctx context.Context, version string, execPath string, opts UpdateOptions) error {
	ver := NormalizeVersion(version)
	if _, ok := parseSemver(ver); !ok {
		return fmt.Errorf("invalid target version %q", version)
	}
	if execPath == "" {
		return errors.New("cannot determine current executable path")
	}
	realExec := execPath
	if resolved, err := filepath.EvalSymlinks(execPath); err == nil {
		realExec = resolved
	}

	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}

	base := strings.TrimRight(opts.DownloadBaseURL, "/")
	if base == "" {
		base = DefaultDownloadBaseURL
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}

	archiveName := fmt.Sprintf("tame_%s_%s_%s.tar.gz", ver, goos, goarch)
	tag := "v" + ver

	// 1. Download and parse checksums.txt
	checksumsURL := fmt.Sprintf("%s/%s/checksums.txt", base, tag)
	checksumData, err := downloadBytes(ctx, client, checksumsURL, 1<<20)
	if err != nil {
		return fmt.Errorf("download checksums.txt: %w", err)
	}
	expectedHash, err := findChecksum(checksumData, archiveName)
	if err != nil {
		return err
	}

	// 2. Download archive and verify SHA-256 before extraction
	archiveURL := fmt.Sprintf("%s/%s/%s", base, tag, archiveName)
	archiveData, err := downloadBytes(ctx, client, archiveURL, 64<<20)
	if err != nil {
		return fmt.Errorf("download release archive %s: %w", archiveName, err)
	}
	sum := sha256.Sum256(archiveData)
	actualHash := hex.EncodeToString(sum[:])
	if !strings.EqualFold(actualHash, expectedHash) {
		return fmt.Errorf("SHA-256 checksum mismatch for %s (got %s, want %s)", archiveName, actualHash, expectedHash)
	}

	// 3. Extract "tame" binary from verified tar.gz
	binBytes, err := extractBinaryFromTarGz(archiveData, "tame")
	if err != nil {
		return fmt.Errorf("extract binary from %s: %w", archiveName, err)
	}

	// 4. Write temp file in same directory and atomically replace executable
	dir := filepath.Dir(realExec)
	tmpFile, err := os.CreateTemp(dir, ".tame-update-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s (try running with sudo if installed in system path): %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(binBytes); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write updated binary: %w", err)
	}
	if err := tmpFile.Chmod(0o755); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod updated binary: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close updated binary: %w", err)
	}

	if err := os.Rename(tmpPath, realExec); err != nil {
		return fmt.Errorf("replace executable %s: %w", realExec, err)
	}
	tmpPath = ""
	return nil
}

func downloadBytes(ctx context.Context, client *http.Client, url string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "tame-cli-updater")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBytes))
}

func findChecksum(checksumsTxt []byte, targetFile string) (string, error) {
	sc := bufio.NewScanner(strings.NewReader(string(checksumsTxt)))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == targetFile {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("checksum entry for %s not found in checksums.txt", targetFile)
}

func extractBinaryFromTarGz(archive []byte, binaryName string) ([]byte, error) {
	gz, err := gzip.NewReader(strings.NewReader(string(archive)))
	if err != nil {
		return nil, err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if path.Base(hdr.Name) == binaryName {
			return io.ReadAll(io.LimitReader(tr, 64<<20))
		}
	}
	return nil, fmt.Errorf("binary %q not found in archive", binaryName)
}

func loadCache(p string) (cachedCheck, bool) {
	data, err := os.ReadFile(p)
	if err != nil {
		return cachedCheck{}, false
	}
	var c cachedCheck
	if err := json.Unmarshal(data, &c); err != nil || c.LatestVersion == "" {
		return cachedCheck{}, false
	}
	return c, true
}

func saveCache(p string, c cachedCheck) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".update-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, p)
}
