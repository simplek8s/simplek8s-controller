package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIRepoBaseAndOwnBinary(t *testing.T) {
	cases := []struct{ in, want string }{
		{"dev", "https://dl.simplek8s.org/simplek8s-nodectl/dev"},
		{"rolling", "https://dl.simplek8s.org/simplek8s-nodectl/rolling"},
		{"stable", defaultCLIRepoURL},
		{"https://example.test/cli/", "https://example.test/cli"},
	}
	for _, tc := range cases {
		if got := cliRepoBase(tc.in); got != tc.want {
			t.Errorf("cliRepoBase(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	exe, err := ownBinaryPath()
	if err != nil || !filepath.IsAbs(exe) {
		t.Fatalf("ownBinaryPath = (%q,%v)", exe, err)
	}
	sum, err := ownBinarySHA()
	if err != nil || len(sum) != 64 {
		t.Fatalf("ownBinarySHA = (%q,%v)", sum, err)
	}
	if _, err := hex.DecodeString(sum); err != nil {
		t.Fatalf("sha not hex: %v", err)
	}
}

func TestReadSelfStateAndRefresh(t *testing.T) {
	_, _ = readSelfState()
	if os.Geteuid() == 0 {
		t.Skip("root would write the host state path")
	}
	// Best-effort write: failure (missing/unwritable /run/simplek8s) is
	// only logged and must not panic.
	refreshSelfState(testLog())
}

func TestDownloadAndInstallExtraErrors(t *testing.T) {
	payload := []byte("bytes")
	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer okSrv.Close()
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer badSrv.Close()
	ctx := context.Background()
	dir := t.TempDir()
	exe := filepath.Join(dir, "nodectl")
	if err := downloadAndInstall(ctx, badSrv.Client(), badSrv.URL, "nodectl.ts.arm64", want, exe); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("404 err = %v", err)
	}
	if err := downloadAndInstall(ctx, okSrv.Client(), "http://[::1", "file", want, exe); err == nil {
		t.Fatal("invalid base URL must fail")
	}
	if err := downloadAndInstall(ctx, okSrv.Client(), okSrv.URL, "file", want, filepath.Join(dir, "missing", "nodectl")); err == nil {
		t.Fatal("missing target dir must fail")
	}
}

func TestRunSelfupdateEarly(t *testing.T) {
	log := testLog()
	t.Setenv(reexecFromEnv, "oldsha")
	t.Setenv(reexecToEnv, "202609061935")
	out := captureOutput(t, false, func() {
		if code := runSelfupdate(log, nil); code != exitOK {
			t.Errorf("reexec runSelfupdate = %d", code)
		}
	})
	if !strings.Contains(out, "updated oldsha -> 202609061935") {
		t.Fatalf("reexec output = %q", out)
	}
	t.Setenv(reexecFromEnv, "")
	if code := runSelfupdate(log, []string{"-h"}); code != exitOK {
		t.Fatalf("help = %d", code)
	}
	if code := runSelfupdate(log, []string{"--bogus"}); code != exitMisuse {
		t.Fatalf("bogus = %d", code)
	}
	if code := runSelfupdate(log, []string{"extra"}); code != exitMisuse {
		t.Fatalf("extra = %d", code)
	}
	if os.Geteuid() == 0 {
		t.Skip("root would contact the network")
	}
	if code := runSelfupdate(log, nil); code != exitMisuse {
		t.Fatalf("non-root runSelfupdate = %d", code)
	}
}

func TestAutoSelfupdateEdges(t *testing.T) {
	log := testLog()
	t.Setenv("NODECTL_NO_SELFUPDATE", "1")
	maybeAutoSelfupdate(log, []string{"--dry-run"})
	t.Setenv("NODECTL_NO_SELFUPDATE", "")
	maybeAutoSelfupdate(log, []string{"--dry-run"})
	if os.Geteuid() == 0 {
		t.Skip("root would attempt the state refresh path")
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer bad.Close()
	oldURL := defaultCLIRepoURL
	defaultCLIRepoURL = bad.URL
	t.Cleanup(func() { defaultCLIRepoURL = oldURL })
	if err := autoSelfupdateAttempt(log); err == nil {
		t.Fatal("autoSelfupdateAttempt against 404 must fail")
	}
}

func TestHandoffExecError(t *testing.T) {
	handoffExec(testLog(), filepath.Join(t.TempDir(), "no-such-binary"), "from", "to")
}
