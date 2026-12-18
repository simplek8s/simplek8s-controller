package main

import (
	"context"
	"embed"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func withFreshJobs(t *testing.T) *jobManager {
	t.Helper()
	old := jobs
	jobs = &jobManager{jobs: map[string]*wizardJob{}}
	t.Cleanup(func() { jobs = old })
	return jobs
}

func withFreshSessions(t *testing.T) *wizardSessions {
	t.Helper()
	old := sessions
	sessions = &wizardSessions{by: map[string]time.Time{}}
	t.Cleanup(func() { sessions = old })
	return sessions
}

func withFreshLimiter(t *testing.T) *wizardLimiter {
	t.Helper()
	old := limiter
	limiter = &wizardLimiter{ips: map[string]*wizardAttempt{}}
	t.Cleanup(func() { limiter = old })
	return limiter
}

func TestParseWizardArgs(t *testing.T) {
	cases := []struct {
		args       []string
		wantListen string
		wantPort   int
		wantCode   int
		wantOK     bool
	}{
		{nil, "0.0.0.0:5443", 5443, exitOK, true},
		{[]string{"--listen", "127.0.0.1:8443"}, "127.0.0.1:8443", 8443, exitOK, true},
		{[]string{"-h"}, "", 0, exitOK, false},
		{[]string{"--bogus"}, "", 0, exitMisuse, false},
		{[]string{"extra"}, "", 0, exitMisuse, false},
		{[]string{"--listen", ":5443"}, "", 0, exitMisuse, false},
		{[]string{"--listen", "nohostport"}, "", 0, exitMisuse, false},
		{[]string{"--listen", "127.0.0.1:0"}, "", 0, exitMisuse, false},
		{[]string{"--listen", "127.0.0.1:70000"}, "", 0, exitMisuse, false},
		{[]string{"--listen", "127.0.0.1:abc"}, "", 0, exitMisuse, false},
	}
	for _, tc := range cases {
		listen, port, code, ok := parseWizardArgs(testLog(), tc.args)
		if ok != tc.wantOK || code != tc.wantCode || listen != tc.wantListen || port != tc.wantPort {
			t.Errorf("parseWizardArgs(%q) = (%q,%d,%d,%v), want (%q,%d,%d,%v)", tc.args, listen, port, code, ok, tc.wantListen, tc.wantPort, tc.wantCode, tc.wantOK)
		}
	}
}

func TestRunWizardEarly(t *testing.T) {
	log := testLog()
	if code := runWizard(log, []string{"-h"}); code != exitOK {
		t.Fatalf("help = %d", code)
	}
	if code := runWizard(log, []string{"--bogus"}); code != exitMisuse {
		t.Fatalf("bogus = %d", code)
	}
	if code := runWizard(log, []string{"--listen", ":1"}); code != exitMisuse {
		t.Fatalf("bad listen = %d", code)
	}
	if os.Geteuid() == 0 {
		t.Skip("root would attempt to serve")
	}
	if code := runWizard(log, nil); code != exitMisuse {
		t.Fatalf("non-root wizard = %d", code)
	}
}

func TestWriteRemoveWizardIssue(t *testing.T) {
	dir := t.TempDir()
	old := wizardIssueDir
	wizardIssueDir = dir
	t.Cleanup(func() { wizardIssueDir = old })
	if err := writeWizardIssue(testLog(), 5443); err != nil {
		t.Fatalf("writeWizardIssue: %v", err)
	}
	raw, err := os.ReadFile(wizardIssueFile())
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != wizardIssueText(5443) {
		t.Fatalf("issue text = %q", raw)
	}
	st, err := os.Stat(wizardIssueFile())
	if err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("issue mode = %v,%v", st.Mode(), err)
	}
	removeWizardIssue(testLog())
	if _, err := os.Stat(wizardIssueFile()); !os.IsNotExist(err) {
		t.Fatalf("issue still present: %v", err)
	}
	removeWizardIssue(testLog()) // absent path is ignored
	// Missing directory fails the write.
	wizardIssueDir = filepath.Join(t.TempDir(), "missing")
	if err := writeWizardIssue(testLog(), 5443); err == nil {
		t.Fatal("write into missing dir must fail")
	}
	// Rename onto a non-empty directory fails, and removal logs only.
	badDir := t.TempDir()
	wizardIssueDir = badDir
	if err := os.MkdirAll(filepath.Join(wizardIssueFile(), "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeWizardIssue(testLog(), 5443); err == nil {
		t.Fatal("rename onto directory must fail")
	}
	removeWizardIssue(testLog())
}

func TestJSONHelpersAndSPA(t *testing.T) {
	rec := httptest.NewRecorder()
	apiError(rec, http.StatusBadRequest, "bad")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"bad"`) {
		t.Fatalf("apiError = %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("apiError missing nosniff")
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"x":"y"}`))
	var dst struct {
		X string `json:"x"`
	}
	if err := readJSON(httptest.NewRecorder(), r, &dst); err != nil || dst.X != "y" {
		t.Fatalf("readJSON valid = (%+v,%v)", dst, err)
	}
	r = httptest.NewRequest("POST", "/", strings.NewReader(`{"unknown":1}`))
	if err := readJSON(httptest.NewRecorder(), r, &dst); err == nil {
		t.Fatal("readJSON unknown field must fail")
	}
	r = httptest.NewRequest("POST", "/", strings.NewReader(`{`))
	if err := readJSON(httptest.NewRecorder(), r, &dst); err == nil {
		t.Fatal("readJSON malformed must fail")
	}
	big := `{"x":"` + strings.Repeat("a", 2<<20) + `"}`
	r = httptest.NewRequest("POST", "/", strings.NewReader(big))
	if err := readJSON(httptest.NewRecorder(), r, &dst); err == nil {
		t.Fatal("readJSON oversized must fail")
	}

	h := spaHandler(testLog())
	for _, tc := range []struct{ path, ctype string }{
		{"/", "text/html; charset=utf-8"},
		{"/app.js", "text/javascript; charset=utf-8"},
		{"/styles.css", "text/css; charset=utf-8"},
		{"/favicon.ico", ""},
		{"/some/client/route", "text/html; charset=utf-8"},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		w := httptest.NewRecorder()
		h(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("spa %s code = %d", tc.path, w.Code)
		}
		if got := w.Header().Get("Content-Type"); got != tc.ctype {
			t.Errorf("spa %s content-type = %q, want %q", tc.path, got, tc.ctype)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("spa %s missing no-store", tc.path)
		}
	}
	oldWeb := wizardWeb
	wizardWeb = embed.FS{}
	t.Cleanup(func() { wizardWeb = oldWeb })
	w := httptest.NewRecorder()
	spaHandler(testLog())(w, httptest.NewRequest("GET", "/x", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("empty web code = %d", w.Code)
	}
}

func TestStateHandlerAndWizardMux(t *testing.T) {
	dir := t.TempDir()
	yaml := filepath.Join(dir, "y.yaml")
	kube := filepath.Join(dir, "k")
	admin := filepath.Join(kube, "a")
	withSeams(t, yaml, kube, admin)
	withFreshSessions(t)
	withFreshJobs(t)
	mux := wizardMux(testLog())

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/state", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"live"`) {
		t.Fatalf("state = %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/disks", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("disks without session = %d", w.Code)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("index = %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	tok, err := sessions.mint()
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/jobs/nope", nil)
	r.AddCookie(&http.Cookie{Name: wizardSessionCookie, Value: tok})
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown job via mux = %d", w.Code)
	}
}

func TestSessionsAndLimiterExtra(t *testing.T) {
	s := &wizardSessions{by: map[string]time.Time{}}
	s.drop("")
	old, _ := s.mint()
	s.mu.Lock()
	s.by["expired"] = time.Now().Add(-time.Minute)
	s.by["live"] = time.Now().Add(time.Hour)
	s.mu.Unlock()
	s.purgeLocked(time.Now())
	if _, ok := s.by["expired"]; ok {
		t.Fatal("purgeLocked kept expired token")
	}
	if _, ok := s.by["live"]; !ok {
		t.Fatal("purgeLocked dropped live token")
	}
	fresh, _ := s.mint()
	if strings.HasPrefix(fresh, old) || fresh == old {
		t.Fatal("mint repeated token")
	}

	l := &wizardLimiter{ips: map[string]*wizardAttempt{}}
	if l.denied("unknown") {
		t.Fatal("unknown IP denied")
	}
	for i := 0; i < 6; i++ {
		l.fail("ip")
	}
	if !l.denied("ip") {
		t.Fatal("6 failures should block")
	}
	l.mu.Lock()
	a := l.ips["ip"]
	a.blocked = time.Now().Add(-time.Second)
	l.mu.Unlock()
	if l.denied("ip") {
		t.Fatal("expired block should lift")
	}
	l.mu.Lock()
	a.window = time.Now().Add(-11 * time.Minute)
	l.mu.Unlock()
	if l.denied("ip") {
		t.Fatal("stale window should clear")
	}
	for i := 0; i < 80; i++ {
		l.fail("ip")
	}
	l.mu.Lock()
	a = l.ips["ip"]
	blockedFor := time.Until(a.blocked)
	l.mu.Unlock()
	if blockedFor <= 0 || blockedFor > 5*time.Minute+time.Second {
		t.Fatalf("backoff blocked for %v", blockedFor)
	}
	l.reset("ip")
	if _, ok := l.ips["ip"]; ok {
		t.Fatal("reset kept attempt")
	}
}

func TestClientIP(t *testing.T) {
	for _, tc := range []struct{ addr, want string }{
		{"1.2.3.4:1234", "1.2.3.4"},
		{"[::1]:80", "::1"},
		{"bogus", "bogus"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.addr
		if got := clientIP(r); got != tc.want {
			t.Errorf("clientIP(%q) = %q, want %q", tc.addr, got, tc.want)
		}
	}
}

func useSuStub(t *testing.T, body string) {
	t.Helper()
	stub := stubSu(t, body)
	old := suCommand
	suCommand = func(ctx context.Context, stdin io.Reader) *exec.Cmd {
		cmd := exec.CommandContext(ctx, stub)
		cmd.Stdin = stdin
		return cmd
	}
	t.Cleanup(func() { suCommand = old })
}

func makeLoginRequest(t *testing.T, host, origin, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequest("POST", "https://"+host+"/api/login", strings.NewReader(body))
	r.Host = host
	r.RemoteAddr = "10.0.0.5:1234"
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	return r
}

func TestLoginHandlerCases(t *testing.T) {
	dir := t.TempDir()
	withSeams(t, filepath.Join(dir, "y"), filepath.Join(dir, "k"), filepath.Join(dir, "k", "a"))
	useSuStub(t, `read -r line; [ "$line" = "good-pw" ] && exit 0 || exit 1`)
	valid := `{"username":"root","password":"good-pw"}`
	t.Run("origin mismatch", func(t *testing.T) {
		withFreshSessions(t)
		withFreshLimiter(t)
		w := httptest.NewRecorder()
		loginHandler(testLog())(w, makeLoginRequest(t, "node:5443", "https://evil.test", valid))
		if w.Code != http.StatusForbidden {
			t.Fatalf("origin mismatch = %d", w.Code)
		}
	})
	t.Run("bad json", func(t *testing.T) {
		withFreshSessions(t)
		withFreshLimiter(t)
		w := httptest.NewRecorder()
		loginHandler(testLog())(w, makeLoginRequest(t, "node:5443", "", `{`))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("bad json = %d", w.Code)
		}
	})
	t.Run("invalid credentials", func(t *testing.T) {
		withFreshSessions(t)
		l := withFreshLimiter(t)
		w := httptest.NewRecorder()
		loginHandler(testLog())(w, makeLoginRequest(t, "node:5443", "", `{"username":"bob","password":"good-pw"}`))
		if w.Code != http.StatusUnauthorized || l.ips["10.0.0.5"] == nil {
			t.Fatalf("invalid user = %d entries=%v", w.Code, l.ips)
		}
		w = httptest.NewRecorder()
		loginHandler(testLog())(w, makeLoginRequest(t, "node:5443", "", `{"username":"root","password":"wrong"}`))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("wrong password = %d", w.Code)
		}
	})
	t.Run("limiter denied", func(t *testing.T) {
		withFreshSessions(t)
		l := withFreshLimiter(t)
		for i := 0; i < 6; i++ {
			l.fail("10.0.0.5")
		}
		w := httptest.NewRecorder()
		loginHandler(testLog())(w, makeLoginRequest(t, "node:5443", "", valid))
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("denied = %d", w.Code)
		}
	})
	t.Run("success", func(t *testing.T) {
		s := withFreshSessions(t)
		l := withFreshLimiter(t)
		w := httptest.NewRecorder()
		loginHandler(testLog())(w, makeLoginRequest(t, "node:5443", "", valid))
		if w.Code != http.StatusOK {
			t.Fatalf("success = %d %s", w.Code, w.Body.String())
		}
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Name != wizardSessionCookie || !s.valid(cookies[0].Value) {
			t.Fatalf("cookies = %v", cookies)
		}
		if _, ok := l.ips["10.0.0.5"]; ok {
			t.Fatal("success must reset limiter")
		}
	})
	t.Run("backend timeout", func(t *testing.T) {
		withFreshSessions(t)
		withFreshLimiter(t)
		oldTimeout := wizardAuthTimeout
		wizardAuthTimeout = 40 * time.Millisecond
		t.Cleanup(func() { wizardAuthTimeout = oldTimeout })
		oldCmd := suCommand
		suCommand = func(ctx context.Context, stdin io.Reader) *exec.Cmd {
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "exec sleep 5")
			cmd.Stdin = stdin
			return cmd
		}
		t.Cleanup(func() { suCommand = oldCmd })
		w := httptest.NewRecorder()
		loginHandler(testLog())(w, makeLoginRequest(t, "node:5443", "", valid))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("timeout = %d", w.Code)
		}
	})
}

func TestLogoutAndWithSessionExtra(t *testing.T) {
	s := withFreshSessions(t)
	dir := t.TempDir()
	withSeams(t, filepath.Join(dir, "y"), filepath.Join(dir, "k"), filepath.Join(dir, "k", "a"))
	tok, _ := s.mint()
	r := httptest.NewRequest("POST", "/api/logout", nil)
	r.AddCookie(&http.Cookie{Name: wizardSessionCookie, Value: tok})
	w := httptest.NewRecorder()
	logoutHandler(testLog())(w, r)
	if w.Code != http.StatusOK || s.valid(tok) {
		t.Fatalf("logout = %d valid=%v", w.Code, s.valid(tok))
	}
	if cs := w.Result().Cookies(); len(cs) != 1 || cs[0].MaxAge != -1 {
		t.Fatalf("logout cookies = %v", cs)
	}
	w = httptest.NewRecorder()
	logoutHandler(testLog())(w, httptest.NewRequest("POST", "/api/logout", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("logout without cookie = %d", w.Code)
	}

	tok, _ = s.mint()
	next := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }
	h := withSession(testLog(), nil, next)
	r = httptest.NewRequest("POST", "/api/x", nil)
	r.AddCookie(&http.Cookie{Name: wizardSessionCookie, Value: tok})
	r.Host = "node:5443"
	r.Header.Set("Origin", "https://evil.test")
	w = httptest.NewRecorder()
	h(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("foreign origin POST = %d", w.Code)
	}
	r = httptest.NewRequest("POST", "/api/x", nil)
	r.AddCookie(&http.Cookie{Name: wizardSessionCookie, Value: tok})
	r.Host = "node:5443"
	r.Header.Set("Origin", "https://node:5443")
	w = httptest.NewRecorder()
	h(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("same origin POST = %d", w.Code)
	}
	r = httptest.NewRequest("GET", "/api/x", nil)
	r.AddCookie(&http.Cookie{Name: wizardSessionCookie, Value: "bogus"})
	w = httptest.NewRecorder()
	h(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("bad session = %d", w.Code)
	}
}

func TestJobManagerAndSnapshot(t *testing.T) {
	m := &jobManager{jobs: map[string]*wizardJob{}}
	j, ok := m.start("kind", "owner", false)
	if !ok || j == nil {
		t.Fatal("non-destructive start failed")
	}
	if m.get(j.id, "other") != nil || m.get("missing", "owner") != nil || m.get(j.id, "owner") != j {
		t.Fatal("job ownership lookup wrong")
	}
	j.report(3<<20, 2<<20)
	j.setTotal(5 << 20)
	for i := 0; i < 205; i++ {
		j.say("line")
	}
	j.finish(jobDone, "done-msg", "")
	snap := j.snapshot()
	if snap.Status != string(jobDone) || snap.DownMiB != 3 || snap.WroteMiB != 2 || snap.TotalMiB != 5 || snap.Message != "done-msg" || len(snap.Log) != 200 {
		t.Fatalf("snapshot = %+v len(log)=%d", snap, len(snap.Log))
	}
}

func TestJobManagerBusyAndRetention(t *testing.T) {
	m := &jobManager{jobs: map[string]*wizardJob{}}
	d1, ok := m.start("install", "a", true)
	if !ok {
		t.Fatal("first destructive start failed")
	}
	if _, ok := m.start("init", "b", true); ok {
		t.Fatal("concurrent destructive start allowed")
	}
	if _, ok := m.start("poll", "b", false); !ok {
		t.Fatal("non-destructive start blocked")
	}
	m.release()
	if _, ok := m.start("init", "b", true); !ok {
		t.Fatal("start after release failed")
	}
	// Retire a finished job older than an hour.
	d1.mu.Lock()
	d1.status = jobDone
	d1.finished = time.Now().Add(-2 * time.Hour)
	d1.mu.Unlock()
	if _, ok := m.start("after", "c", false); !ok {
		t.Fatal("start after retirement failed")
	}
	if m.get(d1.id, "a") != nil {
		t.Fatal("old finished job was not retired")
	}
}

func TestJobHandlerOwnership(t *testing.T) {
	withFreshJobs(t)
	jm := jobs
	j1, _ := jm.start("kind", "tok", false)
	j0, _ := jm.start("kind", "", false)
	h := jobHandler(testLog())
	for _, tc := range []struct {
		name   string
		id     string
		cookie string
		want   int
	}{
		{"owner ok", j1.id, "tok", http.StatusOK},
		{"no cookie owner", j0.id, "", http.StatusOK},
		{"wrong owner", j1.id, "other", http.StatusNotFound},
		{"unknown", "missing", "tok", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/api/jobs/"+tc.id, nil)
			r.SetPathValue("id", tc.id)
			if tc.cookie != "" {
				r.AddCookie(&http.Cookie{Name: wizardSessionCookie, Value: tc.cookie})
			}
			w := httptest.NewRecorder()
			h(w, r)
			if w.Code != tc.want {
				t.Fatalf("job handler = %d, want %d (%s)", w.Code, tc.want, w.Body.String())
			}
		})
	}
}

func TestSameOriginExtra(t *testing.T) {
	r := httptest.NewRequest("POST", "https://node/api", nil)
	r.Host = "node"
	r.Header.Set("Referer", "https://evil/x")
	if sameOrigin(r) {
		t.Fatal("foreign referer must fail")
	}
	r = httptest.NewRequest("POST", "https://node/api", nil)
	r.Host = "node"
	r.Header.Set("Referer", "::bad::")
	if sameOrigin(r) {
		t.Fatal("unparseable referer must fail")
	}
}

func TestLogHelpersNoop(t *testing.T) {
	// Cover writeJSON success and the remaining logger-discarding
	// wrappers without side effects.
	_ = slog.New(slog.NewTextHandler(io.Discard, nil))
	w := httptest.NewRecorder()
	writeJSON(w, http.StatusCreated, map[string]bool{"ok": true})
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("writeJSON = %d %s", w.Code, w.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
}
