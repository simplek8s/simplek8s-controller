package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// captureOutput redirects stdout or stderr around fn and returns what
// was written. Tests in this package run sequentially.
func captureOutput(t *testing.T, stderr bool, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	if stderr {
		old = os.Stderr
	}
	if stderr {
		os.Stderr = w
	} else {
		os.Stdout = w
	}
	defer func() {
		if stderr {
			os.Stderr = old
		} else {
			os.Stdout = old
		}
		_ = r.Close()
	}()
	fn()
	if stderr {
		os.Stderr = old
	} else {
		os.Stdout = old
	}
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func indexServer(t *testing.T, files map[string]string) *httptest.Server {
	t.Helper()
	var body strings.Builder
	for name, sum := range files {
		fmt.Fprintf(&body, "%s  %s\n", sum, name)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body.String())
	})
	mux.HandleFunc("/SHA256SUMS.gpg", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "sig")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestExpandRepoURLAndRepoBase(t *testing.T) {
	cases := []struct{ in, want string }{
		{"dev", "https://dl.simplek8s.org/simplek8s/dev"},
		{"rolling", "https://dl.simplek8s.org/simplek8s/rolling"},
		{"stable", defaultRepoURL},
		{"https://example.test/x", "https://example.test/x"},
	}
	for _, tc := range cases {
		if got := expandRepoURL(tc.in); got != tc.want {
			t.Errorf("expandRepoURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := repoBase("https://example.test/x/"); got != "https://example.test/x" {
		t.Errorf("repoBase trailing slash = %q", got)
	}
	if got := repoBase("https://example.test/x///"); got != "https://example.test/x//" {
		t.Errorf("repoBase multiple slash = %q", got)
	}
}

func TestRequireRoot(t *testing.T) {
	code := requireRoot(testLog())
	want := exitMisuse
	if os.Geteuid() == 0 {
		want = exitOK
	}
	if code != want {
		t.Fatalf("requireRoot = %d, want %d", code, want)
	}
}

func TestOpenStoreAndEnvironmentHelpers(t *testing.T) {
	if st := openStore(testLog()); st == nil {
		t.Fatal("openStore returned nil")
	}
	_ = osRelease()
	_, _ = deviceTree()
	if f, ok := detectFlavor([]string{"simplek8s.202609061935.rpi4.efi"}); !ok || f != "rpi4" {
		t.Fatalf("detectFlavor rpi4 = (%q,%v)", f, ok)
	}
	if c := httpClient(); c == nil || c.Timeout != 5*time.Minute {
		t.Fatalf("httpClient = %+v", c)
	}
	if c := httpClientWithTimeout(2 * time.Second); c == nil || c.Timeout != 2*time.Second {
		t.Fatalf("httpClientWithTimeout = %+v", c)
	}
}

func TestReadFirst(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	writeTestFile(t, a, "first")
	writeTestFile(t, b, "second")
	if got, err := readFirst(filepath.Join(dir, "missing"), a, b); err != nil || got != "first" {
		t.Fatalf("readFirst fallback = (%q,%v)", got, err)
	}
	if got, err := readFirst(b); err != nil || got != "second" {
		t.Fatalf("readFirst direct = (%q,%v)", got, err)
	}
	if _, err := readFirst(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("readFirst missing must fail")
	}
}

func TestDisplayHelpersAndDiff(t *testing.T) {
	stored := "/mnt/boot/simplek8s/simplek8s.202609061935.x86-64.efi"
	if got := tsDisplay(stored); got != "202609061935" {
		t.Errorf("tsDisplay = %q", got)
	}
	if got := tsDisplay("foreign"); got != "foreign" {
		t.Errorf("tsDisplay foreign = %q", got)
	}
	if got := defDisplay(""); got != "(unknown)" {
		t.Errorf("defDisplay empty = %q", got)
	}
	if got := defDisplay(stored); got != "202609061935" {
		t.Errorf("defDisplay stored = %q", got)
	}
	if got := defDisplay("foreign"); got != "foreign" {
		t.Errorf("defDisplay foreign = %q", got)
	}
	deleted, kept := versionsBeforeAfter([]string{"202601010000", "202602010000", "202603010000"}, []string{"202602010000", "202604010000"})
	if len(deleted) != 2 || deleted[0] != "202601010000" || deleted[1] != "202603010000" {
		t.Errorf("deleted = %v", deleted)
	}
	if len(kept) != 2 || kept[0] != "202602010000" || kept[1] != "202604010000" {
		t.Errorf("kept = %v", kept)
	}
}

func TestFetchIndexSuccessAndFailure(t *testing.T) {
	sum := strings.Repeat("a", 64)
	srv := indexServer(t, map[string]string{"simplek8s.202609061935.x86-64.img.zst": sum})
	ctx := context.Background()
	sums, code := fetchIndex(ctx, testLog(), srv.URL, "/dev/null")
	if code != exitOK || sums["simplek8s.202609061935.x86-64.img.zst"] != sum {
		t.Fatalf("fetchIndex = (%v,%d)", sums, code)
	}
	if sums2, err := fetchIndexChecked(ctx, testLog(), srv.URL, "/dev/null"); err != nil || sums2["simplek8s.202609061935.x86-64.img.zst"] != sum {
		t.Fatalf("fetchIndexChecked = (%v,%v)", sums2, err)
	}
	if _, code := fetchIndex(ctx, testLog(), srv.URL, filepath.Join(t.TempDir(), "missing")); code != exitOperational {
		t.Fatalf("missing keyring code = %d", code)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer bad.Close()
	if _, code := fetchIndex(ctx, testLog(), bad.URL, "/dev/null"); code != exitOperational {
		t.Fatalf("404 code = %d", code)
	}
}

func TestParseCheckArgsAndRunCheckEarly(t *testing.T) {
	log := testLog()
	opts, code, ok := parseCheckArgs(log, []string{"--url", "dev", "--keyring", "/dev/null", "--verbose"})
	if !ok || code != exitOK || opts.url != "dev" || opts.keyring != "/dev/null" || !opts.verbose {
		t.Fatalf("parseCheckArgs = %+v,%d,%v", opts, code, ok)
	}
	if _, code, ok := parseCheckArgs(log, []string{"-h"}); ok || code != exitOK {
		t.Fatalf("help = %d,%v", code, ok)
	}
	if _, code, ok := parseCheckArgs(log, []string{"--bogus"}); ok || code != exitMisuse {
		t.Fatalf("bogus = %d,%v", code, ok)
	}
	if _, code, ok := parseCheckArgs(log, []string{"extra"}); ok || code != exitMisuse {
		t.Fatalf("extra = %d,%v", code, ok)
	}
}

func TestRunCheckEarly(t *testing.T) {
	log := testLog()
	if code := runCheck(log, []string{"-h"}); code != exitOK {
		t.Fatalf("runCheck help = %d", code)
	}
	if code := runCheck(log, []string{"--bogus"}); code != exitMisuse {
		t.Fatalf("runCheck bogus = %d", code)
	}
	if os.Geteuid() == 0 {
		t.Skip("root would open a boot session")
	}
	if code := runCheck(log, nil); code != exitMisuse {
		t.Fatalf("runCheck non-root = %d", code)
	}
}

func TestNewestStagedKernelAndVerbose(t *testing.T) {
	got := newestStagedKernel([]string{
		"simplek8s.202601010000.x86-64.efi",
		"junk",
		"simplek8s.202609061935.x86-64.efi",
		"simplek8s.202602010000.x86-64.efi",
	})
	if got != "202609061935" {
		t.Fatalf("newest = %q", got)
	}
	if got := newestStagedKernel(nil); got != "" {
		t.Fatalf("empty newest = %q", got)
	}
	sums := map[string]string{
		"simplek8s.202609061935.x86-64.img.zst": "aa",
		"simplek8s.202609061935.rpi4.img.zst":   "bb",
		"foreign.txt":                           "cc",
	}
	out := captureOutput(t, false, func() {
		printCheckVerbose("x86-64", "https://example.test", "simplek8s.202609061935.x86-64.img.zst", sums, []string{"k1"})
	})
	for _, want := range []string{"url: https://example.test", "artifact: simplek8s.202609061935.x86-64.img.zst", "  202609061935", "  k1"} {
		if !strings.Contains(out, want) {
			t.Errorf("verbose missing %q:\n%s", want, out)
		}
	}
}

func TestParseUpdateArgsAndSelectors(t *testing.T) {
	log := testLog()
	opts, code, ok := parseUpdateArgs(log, []string{"--url", "dev", "--dry-run", "--preserve", "2", "--max-percent-usage", "80", "--next-kernel=false", "202609061935"})
	if !ok || code != exitOK || opts.url != "dev" || !opts.dryRun || opts.preserve != 2 || opts.maxUsage != 80 || opts.nextKernel || opts.wantTS != "202609061935" {
		t.Fatalf("parseUpdateArgs = %+v,%d,%v", opts, code, ok)
	}
}

func TestParseUpdateArgsErrors(t *testing.T) {
	log := testLog()
	if _, code, ok := parseUpdateArgs(log, []string{"-h"}); ok || code != exitOK {
		t.Fatalf("help = %d,%v", code, ok)
	}
	if _, code, ok := parseUpdateArgs(log, []string{"--bogus"}); ok || code != exitMisuse {
		t.Fatalf("bogus = %d,%v", code, ok)
	}
	if _, code, ok := parseUpdateArgs(log, []string{"a", "b"}); ok || code != exitMisuse {
		t.Fatalf("two args = %d,%v", code, ok)
	}
}

func TestRunUpdateEarly(t *testing.T) {
	log := testLog()
	if code := runUpdate(log, []string{"-h"}); code != exitOK {
		t.Fatalf("runUpdate help = %d", code)
	}
	if code := runUpdate(log, []string{"--bogus"}); code != exitMisuse {
		t.Fatalf("runUpdate bogus = %d", code)
	}
	if os.Geteuid() == 0 {
		t.Skip("root would open a boot session")
	}
	if code := runUpdate(log, nil); code != exitMisuse {
		t.Fatalf("runUpdate non-root = %d", code)
	}
}

func TestSelectUpdateReleaseAndCapacity(t *testing.T) {
	sum := strings.Repeat("b", 64)
	files := map[string]string{
		"simplek8s.202601010000.x86-64.img.zst": sum,
		"simplek8s.202609061935.x86-64.img.zst": sum,
	}
	srv := indexServer(t, files)
	ctx := context.Background()
	rel, code := selectUpdateRelease(ctx, testLog(), srv.URL, "/dev/null", "x86-64", "")
	if code != exitOK || rel.TS != "202609061935" {
		t.Fatalf("latest = (%+v,%d)", rel, code)
	}
	rel, code = selectUpdateRelease(ctx, testLog(), srv.URL, "/dev/null", "x86-64", "202601010000")
	if code != exitOK || rel.TS != "202601010000" {
		t.Fatalf("pinned = (%+v,%d)", rel, code)
	}
	if _, code := selectUpdateRelease(ctx, testLog(), srv.URL, "/dev/null", "x86-64", "202501010000"); code != exitOperational {
		t.Fatalf("missing ts code = %d", code)
	}
	if _, code := selectUpdateRelease(ctx, testLog(), srv.URL, "/dev/null", "rpi4", ""); code != exitOperational {
		t.Fatalf("missing flavor code = %d", code)
	}
	if _, code := selectUpdateRelease(ctx, testLog(), "http://127.0.0.1:1", "/dev/null", "x86-64", ""); code != exitOperational {
		t.Fatalf("fetch fail code = %d", code)
	}
	if code := checkBootCapacity(testLog(), t.TempDir()); code != exitOK {
		t.Fatalf("capacity temp = %d", code)
	}
	if code := checkBootCapacity(testLog(), filepath.Join(t.TempDir(), "missing")); code != exitOperational {
		t.Fatalf("capacity missing = %d", code)
	}
}

func TestRunListPurgeBootEarly(t *testing.T) {
	log := testLog()
	if code := runList(log, []string{"-h"}); code != exitOK {
		t.Fatalf("list help = %d", code)
	}
	if code := runList(log, []string{"--bogus"}); code != exitMisuse {
		t.Fatalf("list bogus = %d", code)
	}
	if code := runList(log, []string{"extra"}); code != exitMisuse {
		t.Fatalf("list extra = %d", code)
	}
	if code := runPurge(log, []string{"-h"}); code != exitOK {
		t.Fatalf("purge help = %d", code)
	}
	if code := runPurge(log, []string{"--bogus"}); code != exitMisuse {
		t.Fatalf("purge bogus = %d", code)
	}
	if code := runPurge(log, []string{"extra"}); code != exitMisuse {
		t.Fatalf("purge extra = %d", code)
	}
	if code := runBoot(log, []string{"-h"}); code != exitOK {
		t.Fatalf("boot help = %d", code)
	}
	if code := runBoot(log, []string{"a", "b"}); code != exitMisuse {
		t.Fatalf("boot two args = %d", code)
	}
	if code := runBoot(log, []string{"--bogus"}); code != exitMisuse {
		t.Fatalf("boot bogus = %d", code)
	}
	if os.Geteuid() == 0 {
		t.Skip("root would open a boot session")
	}
	for _, tc := range []struct {
		name string
		run  func() int
		want int
	}{
		{"list", func() int { return runList(log, nil) }, exitMisuse},
		{"purge", func() int { return runPurge(log, nil) }, exitMisuse},
		{"boot show", func() int { return runBoot(log, nil) }, exitMisuse},
		{"boot set", func() int { return runBoot(log, []string{"--dry-run", "202609061935"}) }, exitMisuse},
	} {
		if code := tc.run(); code != tc.want {
			t.Errorf("%s non-root = %d, want %d", tc.name, code, tc.want)
		}
	}
}
