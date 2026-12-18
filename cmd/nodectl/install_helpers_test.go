package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func installTestFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "file")
	writeTestFile(t, p, "content\n")
	return p
}

func expectParseInstall(t *testing.T, args []string, wantOK bool, wantCode int) installOptions {
	t.Helper()
	opts, code, ok := parseInstallArgs(testLog(), args)
	if ok != wantOK || code != wantCode {
		t.Fatalf("parseInstallArgs(%q) = ok %v code %d, want %v %d", args, ok, code, wantOK, wantCode)
	}
	return opts
}

func TestParseInstallArgsValid(t *testing.T) {
	cfg := installTestFile(t)
	opts := expectParseInstall(t, []string{"sda"}, true, exitOK)
	if opts.device != "sda" {
		t.Fatalf("device = %q", opts.device)
	}
	opts = expectParseInstall(t, []string{"--url", "dev", "--dry-run", "--yes", "202609061935", "/dev/sda"}, true, exitOK)
	if opts.wantTS != "202609061935" || opts.device != "/dev/sda" || !opts.dryRun || !opts.assumeYes {
		t.Fatalf("opts = %+v", opts)
	}
	opts = expectParseInstall(t, []string{"--config", cfg, "sda"}, true, exitOK)
	if opts.config != cfg {
		t.Fatalf("config = %q", opts.config)
	}
	pw := installTestFile(t)
	expectParseInstall(t, []string{"--password-file", pw, "sda"}, true, exitOK)
	expectParseInstall(t, []string{"--ssh-key", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIabc u@h", "sda"}, true, exitOK)
}

func TestParseInstallArgsInvalid(t *testing.T) {
	cfg := installTestFile(t)
	dir := t.TempDir()
	expectParseInstall(t, []string{"-h"}, false, exitOK)
	expectParseInstall(t, []string{"--bogus"}, false, exitMisuse)
	expectParseInstall(t, nil, false, exitMisuse)
	expectParseInstall(t, []string{"a", "b", "c"}, false, exitMisuse)
	expectParseInstall(t, []string{"--config", filepath.Join(dir, "missing"), "sda"}, false, exitMisuse)
	expectParseInstall(t, []string{"--config", dir, "sda"}, false, exitMisuse)
	expectParseInstall(t, []string{"--config", cfg, "--ssh-key", "x", "sda"}, false, exitMisuse)
	expectParseInstall(t, []string{"--config", cfg, "--ssh-keys-file", cfg, "sda"}, false, exitMisuse)
	expectParseInstall(t, []string{"--config", cfg, "--password-file", cfg, "sda"}, false, exitMisuse)
	t.Setenv(envRootPassword, "secret")
	expectParseInstall(t, []string{"--config", cfg, "sda"}, false, exitMisuse)
	expectParseInstall(t, []string{"--password-file", filepath.Join(dir, "missing"), "sda"}, false, exitMisuse)
	expectParseInstall(t, []string{"--password-file", dir, "sda"}, false, exitMisuse)
}

func TestStringListStringAndPrepareInstall(t *testing.T) {
	var s stringList
	_ = s.Set("a")
	_ = s.Set("b")
	if s.String() != "a,b" {
		t.Fatalf("stringList.String = %q", s.String())
	}
	// Invalid keys are refused before any root check.
	if _, code := prepareInstall(testLog(), installOptions{keysFlags: stringList{"not-a-key"}}); code != exitMisuse {
		t.Fatalf("bad key prepare = %d", code)
	}
	// Valid keys but a nonexistent device still ends in misuse (root
	// refusal when unprivileged, stat refusal when root).
	opts := installOptions{device: "/definitely/not/a/device", keysFlags: stringList{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIabc u@h"}}
	if _, code := prepareInstall(testLog(), opts); code != exitMisuse {
		t.Fatalf("missing device prepare = %d", code)
	}
}

func TestPrintInstallDryRun(t *testing.T) {
	base := installPlan{opts: installOptions{}, target: "/dev/sda", ts: "202609061935", file: "simplek8s.202609061935.x86-64.img.zst"}
	cases := []struct {
		name string
		plan installPlan
		env  string
		want string
	}{
		{"config", func() installPlan { p := base; p.opts.config = "/tmp/cfg"; return p }(), "", "config: /tmp/cfg"},
		{"password file keys", func() installPlan { p := base; p.opts.passwordFile = "/tmp/pw"; p.keys = []string{"k"}; return p }(), "", "root password from --password-file"},
		{"env", base, "secret", "root password from $" + envRootPassword},
		{"prompt", base, "", "would prompt root password"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envRootPassword, tc.env)
			out := captureOutput(t, false, func() { printInstallDryRun(tc.plan) })
			if !strings.Contains(out, tc.want) || !strings.Contains(out, "device: /dev/sda") {
				t.Fatalf("dry-run output = %q, want %q", out, tc.want)
			}
		})
	}
}

func TestValidateInstallTargetAndBlockDevice(t *testing.T) {
	log := testLog()
	for _, dev := range []string{"/definitely/not/a/device", "null"} {
		if _, _, code := validateInstallTarget(log, dev); code != exitMisuse {
			t.Errorf("validateInstallTarget(%q) = %d, want misuse", dev, code)
		}
	}
	if isBlockDevice(mustStat(t, "/dev/null")) {
		t.Fatal("/dev/null reported as block device")
	}
	if isBlockDevice(mustStat(t, installTestFile(t))) {
		t.Fatal("regular file reported as block device")
	}
}

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestSelectInstallReleaseCases(t *testing.T) {
	sums := map[string]string{
		"simplek8s.202601010000.x86-64.img.zst": "aa",
		"simplek8s.202609061935.x86-64.img.zst": "bb",
	}
	if ts, file, sum, err := selectInstallRelease(sums, "x86-64", ""); err != nil || ts != "202609061935" || file != "simplek8s.202609061935.x86-64.img.zst" || sum != "bb" {
		t.Fatalf("latest = %q %q %q %v", ts, file, sum, err)
	}
	if ts, _, sum, err := selectInstallRelease(sums, "x86-64", "202601010000"); err != nil || ts != "202601010000" || sum != "aa" {
		t.Fatalf("pinned = %q %q %v", ts, sum, err)
	}
	if _, _, _, err := selectInstallRelease(sums, "x86-64", "202501010000"); err == nil {
		t.Fatal("missing pinned ts must fail")
	}
	if _, _, _, err := selectInstallRelease(map[string]string{"simplek8s.202609061935.x86-64.img.zst": ""}, "x86-64", "202609061935"); err == nil {
		t.Fatal("empty checksum must fail")
	}
	if _, _, _, err := selectInstallRelease(sums, "rpi4", ""); err == nil {
		t.Fatal("missing flavor must fail")
	}
}

func TestNormalizeTSSizeAndStatus(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""}, {"  ", ""}, {"latest", ""}, {"202609061935", "202609061935"},
	} {
		if got := normalizeTS(tc.in); got != tc.want {
			t.Errorf("normalizeTS(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/sized", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1234")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/empty", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	if got := installCompressedSize(srv.URL, "sized"); got != 1234 {
		t.Fatalf("size = %d, want 1234", got)
	}
	if got := installCompressedSize(srv.URL, "empty"); got != 0 {
		t.Fatalf("empty size = %d, want 0", got)
	}
	if got := installCompressedSize("http://127.0.0.1:1", "x"); got != 0 {
		t.Fatalf("unreachable size = %d", got)
	}
	if got := installCompressedSize("http://[::1", "x"); got != 0 {
		t.Fatalf("invalid URL size = %d", got)
	}
	if exitCodeStatus(exitMisuse) != http.StatusBadRequest || exitCodeStatus(exitOperational) != http.StatusInternalServerError {
		t.Fatalf("exitCodeStatus mapping wrong")
	}
}

func writeFakeCommands(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestAppendVarPartitionErrors(t *testing.T) {
	log := testLog()
	writeFakeCommands(t, map[string]string{"sfdisk": "exit 1"})
	if code := appendVarPartition(log, "/dev/fake"); code != exitOperational {
		t.Fatalf("sfdisk dump failure code = %d", code)
	}
	writeFakeCommands(t, map[string]string{
		"sfdisk": `if [ "$1" = "--dump" ]; then printf 'label: sgi\n'; exit 0; fi; exit 1`,
	})
	if code := appendVarPartition(log, "/dev/fake"); code != exitOperational {
		t.Fatalf("unsupported label code = %d", code)
	}
	for _, label := range []string{"dos", "gpt"} {
		writeFakeCommands(t, map[string]string{
			"sfdisk": `if [ "$1" = "--dump" ]; then printf 'label: ` + label + `\n'; exit 0; fi; exit 1`,
		})
		if code := appendVarPartition(log, "/dev/fake"); code != exitOperational {
			t.Fatalf("%s append failure code = %d", label, code)
		}
	}
}

func TestWarnForeignLabels(t *testing.T) {
	writeFakeCommands(t, map[string]string{
		"blkid": `printf '/dev/sda\n/dev/sdb\n/dev/sda1\n'`,
	})
	out := captureOutput(t, true, func() { warnForeignLabels("/dev/sda") })
	if !strings.Contains(out, "/dev/sdb") || strings.Contains(out, "/dev/sda1") {
		t.Fatalf("foreign warning = %q", out)
	}
	writeFakeCommands(t, map[string]string{"blkid": "exit 1"})
	if out := captureOutput(t, true, func() { warnForeignLabels("/dev/sda") }); out != "" {
		t.Fatalf("empty blkid error printed %q", out)
	}
	writeFakeCommands(t, map[string]string{"blkid": "printf '/dev/sdc\n'; exit 1"})
	if out := captureOutput(t, true, func() { warnForeignLabels("/dev/sda") }); !strings.Contains(out, "/dev/sdc") {
		t.Fatalf("nonempty blkid error output = %q", out)
	}
}

func TestWriteInstallYAMLCases(t *testing.T) {
	log := testLog()
	sum := sha256.Sum256([]byte("x"))
	_ = sum
	umountOK := `if [ -f "$1/simplek8s/simplek8s.yaml" ]; then cp "$1/simplek8s/simplek8s.yaml" "$CAPTURE"; fi; exit 0`
	capture := filepath.Join(t.TempDir(), "captured")
	t.Setenv("CAPTURE", capture)
	writeFakeCommands(t, map[string]string{"mount": "exit 0", "umount": umountOK})
	if code := writeInstallYAML(log, "/dev/fake1", "", "202609061935", "$6$salt$hash", []string{"ssh-ed25519 AAAA u@h"}); code != exitOK {
		t.Fatalf("minimal write code = %d", code)
	}
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "202609061935") || !strings.Contains(string(raw), "ssh_authorized_keys") {
		t.Fatalf("minimal captured = %q", raw)
	}
	cfg := filepath.Join(t.TempDir(), "custom.yaml")
	writeTestFile(t, cfg, "users: []\n")
	if code := writeInstallYAML(log, "/dev/fake1", cfg, "202609061935", "", nil); code != exitOK {
		t.Fatalf("config write code = %d", code)
	}
	if got, _ := os.ReadFile(capture); string(got) != "users: []\n" {
		t.Fatalf("config captured = %q", got)
	}
	// Missing config file after a successful mount.
	if code := writeInstallYAML(log, "/dev/fake1", filepath.Join(t.TempDir(), "missing"), "x", "", nil); code != exitOperational {
		t.Fatalf("missing config code = %d", code)
	}
	// umount failure only warns.
	writeFakeCommands(t, map[string]string{"mount": "exit 0", "umount": "exit 1"})
	if code := writeInstallYAML(log, "/dev/fake1", "", "202609061935", "$6$x", nil); code != exitOK {
		t.Fatalf("umount fail code = %d", code)
	}
	// mount failure.
	writeFakeCommands(t, map[string]string{"mount": "exit 1", "umount": "exit 0"})
	if code := writeInstallYAML(log, "/dev/fake1", "", "202609061935", "$6$x", nil); code != exitOperational {
		t.Fatalf("mount fail code = %d", code)
	}
	// MkdirAll failure: mount replaces the scratch dir with a file.
	writeFakeCommands(t, map[string]string{"mount": `rm -rf "$2"; touch "$2"; exit 0`, "umount": "exit 0"})
	if code := writeInstallYAML(log, "/dev/fake1", "", "202609061935", "$6$x", nil); code != exitOperational {
		t.Fatalf("mkdir fail code = %d", code)
	}
	// WriteFile failure: make the destination path a directory.
	writeFakeCommands(t, map[string]string{"mount": `mkdir -p "$2/simplek8s/simplek8s.yaml"; exit 0`, "umount": "exit 0"})
	if code := writeInstallYAML(log, "/dev/fake1", "", "202609061935", "$6$x", nil); code != exitOperational {
		t.Fatalf("write fail code = %d", code)
	}
}

func zstdPayload(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func streamServer(t *testing.T, payload map[string][]byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for name, b := range payload {
		b := b
		mux.HandleFunc("/"+name, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(b)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestStreamImageToDiskPaths(t *testing.T) {
	decoded := []byte("hello simplek8s image payload")
	compressed := zstdPayload(t, decoded)
	sum := sha256.Sum256(compressed)
	wantSHA := hex.EncodeToString(sum[:])
	badSum := strings.Repeat("0", 64)
	srv := streamServer(t, map[string][]byte{"good": compressed, "bad": []byte("not-zstd")})
	ctx := context.Background()
	target := filepath.Join(t.TempDir(), "disk.img")
	writeTestFile(t, target, "")

	var gotDown, gotWritten int64
	err := streamImageToDiskReport(ctx, srv.Client(), srv.URL, "good", wantSHA, target, func(d, w int64) {
		gotDown, gotWritten = d, w
	})
	if err != nil {
		t.Fatalf("success stream: %v", err)
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, decoded) || gotDown != int64(len(compressed)) || gotWritten != int64(len(decoded)) {
		t.Fatalf("streamed=%q down=%d written=%d", got, gotDown, gotWritten)
	}

	target2 := filepath.Join(t.TempDir(), "disk2.img")
	writeTestFile(t, target2, "")
	if out := captureOutput(t, true, func() {
		err = streamImageToDisk(ctx, srv.Client(), srv.URL, "good", wantSHA, target2)
	}); err != nil || !strings.Contains(out, "downloaded") {
		t.Fatalf("wrapper err=%v out=%q", err, out)
	}

	if err := streamImageToDisk(ctx, srv.Client(), srv.URL, "good", badSum, target); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("checksum mismatch err = %v", err)
	}
	if err := streamImageToDisk(ctx, srv.Client(), srv.URL, "missing", wantSHA, target); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("404 err = %v", err)
	}
	if err := streamImageToDisk(ctx, srv.Client(), srv.URL, "good", wantSHA, filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("missing target must fail")
	}
	badSHA := sha256.Sum256([]byte("not-zstd"))
	if err := streamImageToDisk(ctx, srv.Client(), srv.URL, "bad", hex.EncodeToString(badSHA[:]), target); err == nil {
		t.Fatal("bad zstd must fail")
	}
	if err := streamImageToDisk(ctx, srv.Client(), "http://[::1", "good", wantSHA, target); err == nil {
		t.Fatal("bad URL must fail")
	}
}

func TestConfirmInstallDestroyAndSummary(t *testing.T) {
	if code := confirmInstallDestroy("/dev/sda", true); code != exitOK {
		t.Fatalf("assumeYes = %d", code)
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	oldStdin := os.Stdin
	os.Stdin = devNull
	defer func() { os.Stdin = oldStdin }()
	if isTerminalStdin() {
		t.Fatal("/dev/null reported as terminal")
	}
	out := captureOutput(t, true, func() {
		if code := confirmInstallDestroy("/dev/sda", false); code != exitMisuse {
			t.Errorf("non-tty confirm code = %d", code)
		}
	})
	if !strings.Contains(out, "--yes") {
		t.Fatalf("non-tty message = %q", out)
	}
	var buf [64]byte
	if err := ioctlTermios(-1, termiosGet, &buf); err == nil {
		t.Fatal("ioctl on invalid fd must fail")
	}
	if _, code := hashInstallPassword(testLog(), "", "test"); code != exitMisuse {
		t.Fatalf("empty password hash code = %d", code)
	}
	if h, code := hashInstallPassword(testLog(), "secret", "test"); code != exitOK || !strings.HasPrefix(h, "$6$") {
		t.Fatalf("hashInstallPassword = (%q,%d)", h, code)
	}
	if got := installSummaryLine("/dev/sda", "202609061935"); !strings.Contains(got, "202609061935") || !strings.Contains(got, "/dev/sda") {
		t.Fatalf("summary line = %q", got)
	}
	writeFakeCommands(t, map[string]string{"blkid": "exit 0"})
	var stderr string
	stdout := captureOutput(t, false, func() {
		stderr = captureOutput(t, true, func() { printInstallSummary("/dev/sda", "202609061935") })
	})
	if !strings.Contains(stdout, "Installed SimpleK8s 202609061935 on /dev/sda") {
		t.Fatalf("summary output = %q", stdout)
	}
	_ = stderr
	_ = io.Discard
}
