package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSSHPublicKeysDirect(t *testing.T) {
	keys, err := parseSSHPublicKeys("\n  ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIabc u@h\n\n")
	if err != nil || len(keys) != 1 || !strings.HasPrefix(keys[0], "ssh-ed25519 ") {
		t.Fatalf("parseSSHPublicKeys = (%v,%v)", keys, err)
	}
	if _, err := parseSSHPublicKeys("ssh-ed25519 AAAA ok\nnot-a-key\n"); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("bad key err = %v", err)
	}
}

func TestInstallHandlerEarly(t *testing.T) {
	log := testLog()
	cases := []struct {
		name string
		body string
		want int
	}{
		{"bad json", `{`, http.StatusBadRequest},
		{"missing device", `{}`, http.StatusBadRequest},
		{"confirm mismatch", `{"device":"/dev/null","confirmDevice":"/dev/other","password":"pw","passwordConfirm":"pw"}`, http.StatusBadRequest},
		{"target refused", `{"device":"/dev/null","confirmDevice":"/dev/null","password":"pw","passwordConfirm":"pw"}`, http.StatusBadRequest},
		{"missing device path", `{"device":"/no/such/device","confirmDevice":"/no/such/device","password":"pw","passwordConfirm":"pw"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			installHandler(log)(w, httptest.NewRequest("POST", "/api/install", strings.NewReader(tc.body)))
			if w.Code != tc.want {
				t.Fatalf("code = %d, want %d body=%s", w.Code, tc.want, w.Body.String())
			}
		})
	}
}

func TestRunInstallEarly(t *testing.T) {
	log := testLog()
	if code := runInstall(log, []string{"-h"}); code != exitOK {
		t.Fatalf("help = %d", code)
	}
	if code := runInstall(log, []string{"--bogus"}); code != exitMisuse {
		t.Fatalf("bogus = %d", code)
	}
	if code := runInstall(log, nil); code != exitMisuse {
		t.Fatalf("no args = %d", code)
	}
	// Invalid keys are rejected before the root gate.
	if code := runInstall(log, []string{"--ssh-key", "bad", "sda"}); code != exitMisuse {
		t.Fatalf("bad key = %d", code)
	}
	// Nonexistent target fails safely with or without root.
	if code := runInstall(log, []string{"/definitely/not/a/device"}); code != exitMisuse {
		t.Fatalf("bad device = %d", code)
	}
}

func TestRunInstallJobFailures(t *testing.T) {
	log := testLog()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer bad.Close()
	withFreshJobs(t)
	m := jobs
	target := filepath.Join(t.TempDir(), "disk.img")
	writeTestFile(t, target, "")
	j, ok := m.start("install", "owner", true)
	if !ok {
		t.Fatal("job start failed")
	}
	runInstallJob(log, j, target, bad.URL, "missing", strings.Repeat("0", 64), "202609061935", "password", "hash", nil, "")
	snap := j.snapshot()
	if snap.Status != string(jobFailed) || !strings.Contains(snap.Error, "install failed") {
		t.Fatalf("stream failure snapshot = %+v", snap)
	}
	if next, ok := m.start("install", "owner", true); !ok || next == nil {
		t.Fatal("busy flag not released after failure")
	}

	decoded := []byte("install image bytes")
	compressed := zstdPayload(t, decoded)
	sum := sha256.Sum256(compressed)
	srv := streamServer(t, map[string][]byte{"img.zst": compressed})
	writeFakeCommands(t, map[string]string{"sfdisk": "exit 1"})
	withFreshJobs(t)
	m = jobs
	target2 := filepath.Join(t.TempDir(), "disk2.img")
	writeTestFile(t, target2, "")
	j2, ok := m.start("install", "owner", true)
	if !ok {
		t.Fatal("second job start failed")
	}
	runInstallJob(log, j2, target2, srv.URL, "img.zst", hex.EncodeToString(sum[:]), "202609061935", "password", "", nil, "")
	snap = j2.snapshot()
	if snap.Status != string(jobFailed) || snap.Error != "partitioning /var failed" {
		t.Fatalf("append failure snapshot = %+v", snap)
	}
}

func TestRebootHandlerAndUsage(t *testing.T) {
	log := testLog()
	writeFakeCommands(t, map[string]string{"reboot": "exit 0"})
	cases := []struct {
		name string
		body string
		want int
	}{
		{"bad json", `{`, http.StatusBadRequest},
		{"confirm false", `{"confirm":false}`, http.StatusBadRequest},
		{"confirm true", `{"confirm":true}`, http.StatusAccepted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			rebootHandler(log)(w, httptest.NewRequest("POST", "/api/reboot", strings.NewReader(tc.body)))
			if w.Code != tc.want {
				t.Fatalf("code = %d, want %d body=%s", w.Code, tc.want, w.Body.String())
			}
		})
	}
	t.Setenv("PATH", t.TempDir())
	w := httptest.NewRecorder()
	rebootHandler(log)(w, httptest.NewRequest("POST", "/api/reboot", strings.NewReader(`{"confirm":true}`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("missing reboot command = %d", w.Code)
	}
	out := captureOutput(t, true, func() { usage() })
	if !strings.Contains(out, "Usage: nodectl <command> [flags]") || !strings.Contains(out, "selfupdate") {
		t.Fatalf("usage output = %q", out)
	}
}
