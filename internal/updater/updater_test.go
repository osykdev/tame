package updater

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func makeTarGz(t *testing.T, fileName string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name:     fileName,
		Mode:     0o755,
		Size:     int64(len(body)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.1.1", "0.1.2", -1},
		{"v0.1.2", "v0.1.10", -1},
		{"0.1.2", "0.1.2", 0},
		{"v0.2.0", "0.1.9", 1},
		{"dev", "0.1.2", 0},
	}
	for _, tc := range cases {
		if got := CompareSemver(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareSemver(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestCheckForUpdateRedirectAnd24hCacheAndOptOut(t *testing.T) {
	t.Setenv("TAME_NO_UPDATE_CHECK", "")
	cachePath := filepath.Join(t.TempDir(), "update_check.json")
	var hits int32

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&hits, 1)
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://github.com/osykdev/tame/releases/tag/v0.1.2"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}),
	}

	baseNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	// Default live check hits network every time so newly published releases appear immediately
	res, err := CheckForUpdate(context.Background(), "0.1.1", CheckOptions{
		HTTPClient: httpClient,
		Now:        func() time.Time { return baseNow },
	})
	if err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if !res.UpdateAvailable || res.LatestVersion != "0.1.2" || res.FromCache {
		t.Fatalf("unexpected live check result: %+v", res)
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("expected 1 network hit, got %d", hits)
	}

	// Second default live check also queries live (no stale 24h block)
	resLive2, err := CheckForUpdate(context.Background(), "0.1.1", CheckOptions{
		HTTPClient: httpClient,
		Now:        func() time.Time { return baseNow.Add(1 * time.Minute) },
	})
	if err != nil || resLive2.FromCache || atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("expected second default check to query live, got res=%+v hits=%d err=%v", resLive2, hits, err)
	}

	// Opt-in UseCache writes and serves from 24h local cache
	_, err = CheckForUpdate(context.Background(), "0.1.1", CheckOptions{
		CachePath:  cachePath,
		UseCache:   true,
		HTTPClient: httpClient,
		Now:        func() time.Time { return baseNow },
	})
	if err != nil {
		t.Fatalf("CheckForUpdate cache prime: %v", err)
	}
	res2, err := CheckForUpdate(context.Background(), "0.1.1", CheckOptions{
		CachePath:  cachePath,
		UseCache:   true,
		HTTPClient: httpClient,
		Now:        func() time.Time { return baseNow.Add(3 * time.Hour) },
	})
	if err != nil {
		t.Fatalf("CheckForUpdate cached: %v", err)
	}
	if !res2.FromCache || !res2.UpdateAvailable || atomic.LoadInt32(&hits) != 3 {
		t.Fatalf("expected cached hit without network call, got res=%+v hits=%d", res2, hits)
	}

	// Opt-out via env var skips passive live check cleanly
	t.Setenv("TAME_NO_UPDATE_CHECK", "1")
	res3, err := CheckForUpdate(context.Background(), "0.1.1", CheckOptions{
		HTTPClient: httpClient,
		Now:        func() time.Time { return baseNow.Add(48 * time.Hour) },
	})
	if err != nil || res3.UpdateAvailable || atomic.LoadInt32(&hits) != 3 {
		t.Fatalf("expected opt-out skip, got res=%+v err=%v hits=%d", res3, err, hits)
	}
}

func TestDetectInstallMethod(t *testing.T) {
	if got := DetectInstallMethod("/opt/homebrew/Cellar/tame/0.1.1/bin/tame", "0.1.1"); got != MethodHomebrew {
		t.Errorf("expected MethodHomebrew, got %s", got)
	}
	if got := DetectInstallMethod("/usr/local/bin/tame", "0.1.1"); got != MethodBinary {
		t.Errorf("expected MethodBinary, got %s", got)
	}
	if got := DetectInstallMethod("/tmp/bin/tame", "dev"); got != MethodDev {
		t.Errorf("expected MethodDev, got %s", got)
	}
}

func TestPerformUpdateHomebrewAndBinarySHA256Verification(t *testing.T) {
	// 1. Homebrew path delegates to brew upgrade
	var brewCalled bool
	redirectClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://github.com/osykdev/tame/releases/tag/v0.1.2"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}),
	}
	out, err := PerformUpdate(context.Background(), "0.1.1", UpdateOptions{
		CheckOptions: CheckOptions{CachePath: filepath.Join(t.TempDir(), "c.json"), HTTPClient: redirectClient},
		ExecPath:     "/opt/homebrew/Cellar/tame/0.1.1/bin/tame",
		RunBrewUpgrade: func(_ context.Context, _, _ io.Writer) error {
			brewCalled = true
			return nil
		},
	})
	if err != nil || !brewCalled || out.Method != MethodHomebrew || out.NewVersion != "0.1.2" {
		t.Fatalf("unexpected homebrew update result: out=%+v brewCalled=%v err=%v", out, brewCalled, err)
	}

	// 2. Binary self-update verifies SHA-256 and atomically replaces executable
	binDir := t.TempDir()
	execPath := filepath.Join(binDir, "tame")
	_ = os.WriteFile(execPath, []byte("old-binary"), 0o755)

	newBin := []byte("new-tame-0.1.2-binary")
	archive := makeTarGz(t, "tame", newBin)
	sum := sha256.Sum256(archive)
	checksumsTxt := fmt.Sprintf("%s  tame_0.1.2_darwin_arm64.tar.gz\n", hex.EncodeToString(sum[:]))

	dlClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(checksumsTxt))}, nil
			case strings.HasSuffix(r.URL.Path, "tame_0.1.2_darwin_arm64.tar.gz"):
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(archive))}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("404"))}, nil
			}
		}),
	}

	if err := SelfUpdateBinary(context.Background(), "0.1.2", execPath, UpdateOptions{
		CheckOptions: CheckOptions{HTTPClient: dlClient},
		GOOS:         "darwin",
		GOARCH:       "arm64",
	}); err != nil {
		t.Fatalf("SelfUpdateBinary failed: %v", err)
	}
	gotBin, _ := os.ReadFile(execPath)
	if string(gotBin) != string(newBin) {
		t.Fatalf("expected replaced binary %q, got %q", string(newBin), string(gotBin))
	}

	// 3. Tampered archive must be rejected by SHA-256 verification without touching executable!
	tamperedClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/checksums.txt") {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(checksumsTxt))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader([]byte("tampered-bytes")))}, nil
		}),
	}
	err = SelfUpdateBinary(context.Background(), "0.1.2", execPath, UpdateOptions{
		CheckOptions: CheckOptions{HTTPClient: tamperedClient},
		GOOS:         "darwin",
		GOARCH:       "arm64",
	})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got %v", err)
	}
}
