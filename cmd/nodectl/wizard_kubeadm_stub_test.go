package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeKubeadm(t *testing.T, body string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "kubeadm")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := wizardKubeadmPath
	wizardKubeadmPath = p
	t.Cleanup(func() { wizardKubeadmPath = old })
}

func withHostsSeam(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hosts")
	writeTestFile(t, p, "127.0.0.1 localhost\n")
	old := wizardHostsPath
	wizardHostsPath = p
	t.Cleanup(func() { wizardHostsPath = old })
	return p
}

func waitJobDone(t *testing.T, m *jobManager, id string) jobSnapshot {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		j := m.get(id, "")
		if j == nil {
			j = m.get(id, "tok")
		}
		if j != nil {
			snap := j.snapshot()
			if snap.Status != string(jobRunning) {
				return snap
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s did not finish", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func decodeJobID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start code = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["job"] == "" {
		t.Fatalf("no job id in %s", rec.Body.String())
	}
	return resp["job"]
}

func TestApplyHostname(t *testing.T) {
	log := testLog()
	p := withHostsSeam(t)
	writeFakeCommands(t, map[string]string{"hostnamectl": "exit 0"})
	if err := applyHostname(log, "wk3"); err != nil {
		t.Fatalf("applyHostname: %v", err)
	}
	raw, _ := os.ReadFile(p)
	if !strings.Contains(string(raw), "127.0.1.1 wk3") {
		t.Fatalf("hosts = %q", raw)
	}
	writeFakeCommands(t, map[string]string{"hostnamectl": "exit 1"})
	if err := applyHostname(log, "wk3"); err == nil || !strings.Contains(err.Error(), "set-hostname") {
		t.Fatalf("hostnamectl failure err = %v", err)
	}
	writeFakeCommands(t, map[string]string{"hostnamectl": "exit 0"})
	old := wizardHostsPath
	wizardHostsPath = filepath.Join(t.TempDir(), "missing")
	t.Cleanup(func() { wizardHostsPath = old })
	if err := applyHostname(log, "wk3"); err == nil || !strings.Contains(err.Error(), "reading hosts") {
		t.Fatalf("missing hosts err = %v", err)
	}
	if os.Geteuid() == 0 {
		return
	}
	ro := filepath.Join(t.TempDir(), "ro-hosts")
	writeTestFile(t, ro, "127.0.0.1 localhost\n")
	if err := os.Chmod(ro, 0o444); err != nil {
		t.Fatal(err)
	}
	wizardHostsPath = ro
	if err := applyHostname(log, "wk3"); err == nil || !strings.Contains(err.Error(), "writing hosts") {
		t.Fatalf("readonly hosts err = %v", err)
	}
}

func TestEnsureRuntimesFailures(t *testing.T) {
	log := testLog()
	writeFakeCommands(t, map[string]string{"systemctl": "exit 1"})
	if err := ensureRuntimes(context.Background(), log, nil); err == nil || !strings.Contains(err.Error(), "enabling containerd") {
		t.Fatalf("enable failure err = %v", err)
	}
	writeFakeCommands(t, map[string]string{
		"systemctl": `if [ "$1" = "enable" ]; then exit 0; fi; exit 1`,
	})
	if err := ensureRuntimes(context.Background(), log, nil); err == nil || !strings.Contains(err.Error(), "starting containerd") {
		t.Fatalf("start failure err = %v", err)
	}
}

func TestKubeadmRunFailureAndDecode(t *testing.T) {
	fakeKubeadm(t, "printf '\\n\\nerr secret\\n'; exit 1")
	ctx := context.Background()
	out, err := kubeadmRun(ctx, testLog(), nil, []string{"bogus"}, []string{"secret"})
	if err == nil || !strings.Contains(err.Error(), "kubeadm bogus failed") {
		t.Fatalf("error = %v", err)
	}
	if !strings.Contains(out, "err secret") {
		t.Fatalf("raw out = %q", out)
	}
	fakeKubeadm(t, "exec sleep 5")
	oldTimeout := wizardKubeTimeout
	wizardKubeTimeout = 40 * time.Millisecond
	t.Cleanup(func() { wizardKubeTimeout = oldTimeout })
	if _, err := kubeadmRun(ctx, testLog(), nil, []string{"slow"}, nil); err == nil {
		t.Fatal("timeout must fail")
	}
	docs := decodeTokenStream([]byte("{\"description\":\"no token\"}\n{\"token\":\"abc\"}\nnot-json\n"))
	if len(docs) != 1 || docs[0].Token != "abc" {
		t.Fatalf("decodeTokenStream = %+v", docs)
	}
	if got := decodeTokenStream([]byte("")); len(got) != 0 {
		t.Fatalf("empty stream = %+v", got)
	}
}

func TestTokenExpiry(t *testing.T) {
	ctx := context.Background()
	fakeKubeadm(t, `printf '{"token":"abcdef.0123456789abcdef","expires":"2026-09-28T00:00:00Z"}\n'`)
	if got := tokenExpiry(ctx, testLog(), "abcdef.0123456789abcdef"); got != "2026-09-28T00:00:00Z" {
		t.Fatalf("tokenExpiry = %q", got)
	}
	if got := tokenExpiry(ctx, testLog(), "bad"); got != "" {
		t.Fatalf("bad token expiry = %q", got)
	}
	fakeKubeadm(t, "exit 1")
	if got := tokenExpiry(ctx, testLog(), "abcdef.0123456789abcdef"); got != "" {
		t.Fatalf("failed list expiry = %q", got)
	}
}

func TestKubeInitHandler(t *testing.T) {
	withFreshJobs(t)
	m := jobs
	withHostsSeam(t)
	valid := `{"advertiseAddress":"192.168.1.10","hostname":"cp1"}`
	cases := []struct {
		name string
		body string
		want int
	}{
		{"bad json", `{`, http.StatusBadRequest},
		{"bad address", `{"advertiseAddress":"nope","hostname":"cp1"}`, http.StatusBadRequest},
		{"bad hostname", `{"advertiseAddress":"192.168.1.10","hostname":"Bad_Host"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			kubeInitHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/init", strings.NewReader(tc.body)))
			if w.Code != tc.want {
				t.Fatalf("code = %d, want %d", w.Code, tc.want)
			}
		})
	}
	// Conflict while another destructive job holds the slot.
	hold, _ := m.start("other", "x", true)
	w := httptest.NewRecorder()
	kubeInitHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/init", strings.NewReader(valid)))
	if w.Code != http.StatusConflict {
		t.Fatalf("conflict = %d", w.Code)
	}
	_ = hold
	m.release()

	writeFakeCommands(t, map[string]string{"hostnamectl": "exit 1"})
	w = httptest.NewRecorder()
	kubeInitHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/init", strings.NewReader(valid)))
	id := decodeJobID(t, w)
	snap := waitJobDone(t, m, id)
	if snap.Status != string(jobFailed) || snap.Error != "setting hostname failed" {
		t.Fatalf("job snapshot = %+v", snap)
	}

	writeFakeCommands(t, map[string]string{"hostnamectl": "exit 0", "systemctl": "exit 1"})
	w = httptest.NewRecorder()
	kubeInitHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/init", strings.NewReader(valid)))
	id = decodeJobID(t, w)
	snap = waitJobDone(t, m, id)
	if snap.Status != string(jobFailed) || !strings.Contains(snap.Error, "enabling containerd") {
		t.Fatalf("runtimes snapshot = %+v", snap)
	}
}

func TestKubeJoinHandler(t *testing.T) {
	withFreshJobs(t)
	m := jobs
	withHostsSeam(t)
	validBody := `{"config":` + string(joinBlob("worker", "wk3", "")) + `}`
	cases := []struct {
		name string
		body string
		want int
	}{
		{"bad json", `{`, http.StatusBadRequest},
		{"missing config", `{}`, http.StatusBadRequest},
		{"bad config", `{"config":{"role":"etcd"}}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			kubeJoinHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/join", strings.NewReader(tc.body)))
			if w.Code != tc.want {
				t.Fatalf("code = %d, want %d", w.Code, tc.want)
			}
		})
	}
	hold, _ := m.start("other", "x", true)
	w := httptest.NewRecorder()
	kubeJoinHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/join", strings.NewReader(validBody)))
	if w.Code != http.StatusConflict {
		t.Fatalf("conflict = %d", w.Code)
	}
	_ = hold
	m.release()
	writeFakeCommands(t, map[string]string{"hostnamectl": "exit 1"})
	w = httptest.NewRecorder()
	kubeJoinHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/join", strings.NewReader(validBody)))
	id := decodeJobID(t, w)
	snap := waitJobDone(t, m, id)
	if snap.Status != string(jobFailed) || snap.Error != "setting hostname failed" {
		t.Fatalf("join snapshot = %+v", snap)
	}
}

func kubeSuccessScript(t *testing.T) string {
	t.Helper()
	key := strings.Repeat("b", 64)
	hash := "sha256:" + strings.Repeat("a", 64)
	return fmt.Sprintf(`case "$1 $2" in
  "certs certificate-key") printf '%%s\n' %s ;;
  "init phase") exit 0 ;;
  "token create") printf 'kubeadm join 192.168.1.10:6443 --token abcdef.0123456789abcdef --discovery-token-ca-cert-hash %s\n' ;;
  "token list") printf '{"token":"abcdef.0123456789abcdef","expires":"2026-09-28T00:00:00Z","description":"wizard:wk3"}\n' ;;
  "token delete") exit 0 ;;
esac`, key, hash)
}

func TestKubeTokenCreateHandlers(t *testing.T) {
	fakeKubeadm(t, kubeSuccessScript(t))
	for _, role := range []string{"worker", "control-plane"} {
		t.Run(role, func(t *testing.T) {
			body := fmt.Sprintf(`{"role":%q,"hostname":"wk3"}`, role)
			w := httptest.NewRecorder()
			kubeTokenCreateHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/tokens", strings.NewReader(body)))
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d body=%s", w.Code, w.Body.String())
			}
			var resp map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp["role"] != role || resp["expires"] != "2026-09-28T00:00:00Z" {
				t.Fatalf("resp = %+v", resp)
			}
			cmd, _ := resp["command"].(string)
			if !strings.Contains(cmd, "hostnamectl set-hostname wk3") || !strings.Contains(cmd, "kubeadm join") {
				t.Fatalf("command = %q", cmd)
			}
			if role == "worker" {
				if _, ok := resp["workerCommand"]; ok {
					t.Fatalf("worker response has workerCommand: %+v", resp)
				}
			} else if !strings.Contains(fmt.Sprint(resp["command"]), "--control-plane --certificate-key") {
				t.Fatalf("cp command = %v", resp["command"])
			}
			if _, ok := resp["joinJson"]; !ok {
				t.Fatalf("joinJson missing: %+v", resp)
			}
		})
	}
}

func TestKubeTokenCreateFailures(t *testing.T) {
	badKey := strings.Repeat("z", 64)
	validKey := strings.Repeat("b", 64)
	validHash := "sha256:" + strings.Repeat("a", 64)
	joinLine := "printf 'kubeadm join 192.168.1.10:6443 --token abcdef.0123456789abcdef --discovery-token-ca-cert-hash " + validHash + "\\n'"
	cases := []struct {
		name  string
		body  string
		body2 string
		want  int
	}{
		{"bad json", `{`, "", http.StatusBadRequest},
		{"bad role", `{"role":"etcd","hostname":"wk3"}`, "", http.StatusBadRequest},
		{"bad hostname", `{"role":"worker","hostname":"Bad!"}`, "", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			kubeTokenCreateHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/tokens", strings.NewReader(tc.body)))
			if w.Code != tc.want {
				t.Fatalf("code = %d, want %d", w.Code, tc.want)
			}
		})
	}
	steps := []struct {
		name   string
		script string
		body   string
		want   int
	}{
		{"cert key command fails", `case "$1 $2" in "certs certificate-key") exit 1;; esac; exit 0`, `{"role":"control-plane","hostname":"wk3"}`, http.StatusInternalServerError},
		{"cert key bad shape", `case "$1 $2" in "certs certificate-key") printf 'bad\n';; esac; exit 0`, `{"role":"control-plane","hostname":"wk3"}`, http.StatusInternalServerError},
		{"upload certs fails", `case "$1 $2" in "certs certificate-key") printf '%s\n' ` + validKey + `;; "init phase") exit 1;; esac; exit 0`, `{"role":"control-plane","hostname":"wk3"}`, http.StatusInternalServerError},
		{"token create fails", `case "$1 $2" in "token create") exit 1;; esac; exit 0`, `{"role":"worker","hostname":"wk3"}`, http.StatusInternalServerError},
		{"parse join fails", `case "$1 $2" in "token create") printf 'garbage\n';; esac; exit 0`, `{"role":"worker","hostname":"wk3"}`, http.StatusInternalServerError},
	}
	for _, tc := range steps {
		t.Run(tc.name, func(t *testing.T) {
			fakeKubeadm(t, tc.script)
			w := httptest.NewRecorder()
			kubeTokenCreateHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/tokens", strings.NewReader(tc.body)))
			if w.Code != tc.want {
				t.Fatalf("code = %d, want %d body=%s", w.Code, tc.want, w.Body.String())
			}
		})
	}
	// Token list failure leaves expires empty but still returns 200.
	script := `case "$1 $2" in "token create") ` + joinLine + `;; "token list") exit 1;; esac; exit 0`
	fakeKubeadm(t, script)
	w := httptest.NewRecorder()
	kubeTokenCreateHandler(testLog())(w, httptest.NewRequest("POST", "/api/kubeadm/tokens", strings.NewReader(`{"role":"worker","hostname":"wk3"}`)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"expires":""`) {
		t.Fatalf("list failure = %d %s", w.Code, w.Body.String())
	}
	_ = badKey
}

func TestKubeTokenListAndDelete(t *testing.T) {
	fakeKubeadm(t, `printf '{"token":"abcdef.0123456789abcdef","description":"one","expires":"e1"}\n{"token":"ghijkl.1111111111111111","description":"two","expires":"e2"}\n'`)
	w := httptest.NewRecorder()
	kubeTokenListHandler(testLog())(w, httptest.NewRequest("GET", "/api/kubeadm/tokens", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"abcdef"`) || !strings.Contains(w.Body.String(), `"id":"ghijkl"`) {
		t.Fatalf("list = %d %s", w.Code, w.Body.String())
	}
	fakeKubeadm(t, "exit 1")
	w = httptest.NewRecorder()
	kubeTokenListHandler(testLog())(w, httptest.NewRequest("GET", "/api/kubeadm/tokens", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("list failure = %d", w.Code)
	}

	fakeKubeadm(t, "exit 0")
	w = httptest.NewRecorder()
	r := httptest.NewRequest("DELETE", "/api/kubeadm/tokens/bad", nil)
	r.SetPathValue("id", "invalid-id")
	kubeTokenDeleteHandler(testLog())(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid delete id = %d", w.Code)
	}
	w = httptest.NewRecorder()
	r = httptest.NewRequest("DELETE", "/api/kubeadm/tokens/abcdef", nil)
	r.SetPathValue("id", "abcdef")
	kubeTokenDeleteHandler(testLog())(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("delete = %d %s", w.Code, w.Body.String())
	}
	fakeKubeadm(t, "exit 1")
	w = httptest.NewRecorder()
	r = httptest.NewRequest("DELETE", "/api/kubeadm/tokens/abcdef", nil)
	r.SetPathValue("id", "abcdef")
	kubeTokenDeleteHandler(testLog())(w, r)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("delete failure = %d", w.Code)
	}
}
