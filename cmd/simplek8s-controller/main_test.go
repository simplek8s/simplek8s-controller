package main

import (
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kubetest"
)

func TestLogLevelFromEnv(t *testing.T) {
	cases := []struct {
		in   string
		want slog.Level
	}{
		{"debug", slog.LevelDebug},
		{" DEBUG ", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"warning", slog.LevelWarn},
		{"WARN", slog.LevelWarn},
		{"error", slog.LevelError},
		{"bogus", slog.LevelInfo},
	}
	for _, c := range cases {
		if got := logLevelFromEnv(c.in); got != c.want {
			t.Errorf("logLevelFromEnv(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func envWith(overrides map[string]string) []string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i >= 0 {
			env[kv[:i]] = kv[i+1:]
		}
	}
	for k, v := range overrides {
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// TestMainProcess covers main()'s os.Exit failure paths in a child
// process (calling os.Exit in-process would terminate the test binary).
// It is also the helper entry point used by that child.
func TestMainProcess(t *testing.T) {
	if os.Getenv("SKC_HELPER_MAIN") == "1" {
		os.Args = append([]string{"simplek8s-controller"}, strings.Fields(os.Getenv("SKC_MAIN_ARGS"))...)
		main()
		return
	}

	cases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "missing required env",
			env: map[string]string{
				"SKC_HELPER_MAIN":         "1",
				"SKC_MAIN_ARGS":           "",
				"NODE_NAME":               "",
				"POD_NAME":                "",
				"POD_UID":                 "",
				"SIMPLEK8S_API_TOKEN":     "",
				"SIMPLEK8S_LOG_LEVEL":     "",
				"POD_NAMESPACE":           "",
				"KUBERNETES_SERVICE_HOST": "",
			},
		},
		{
			name: "engine build error",
			env: map[string]string{
				"SKC_HELPER_MAIN":     "1",
				"SKC_MAIN_ARGS":       "-kube-apiserver=http://127.0.0.1:1 -creds-dir=/nonexistent",
				"NODE_NAME":           "w1",
				"POD_NAME":            "p",
				"POD_UID":             "u",
				"POD_NAMESPACE":       "default",
				"SIMPLEK8S_API_TOKEN": "tok",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestMainProcess$")
			cmd.Env = envWith(tc.env)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("main exited 0, want failure; output:\n%s", out)
			}
			ee, ok := err.(*exec.ExitError)
			if !ok || ee.ExitCode() != 1 {
				t.Fatalf("main exited with %v, want exit code 1; output:\n%s", err, out)
			}
		})
	}
}

// TestMainSuccessAndShutdown runs main in-process with flags/env pointed
// at the fake API, waits for /livez, then signals SIGTERM to exercise the
// normal startup and graceful shutdown paths without os.Exit.
func TestMainSuccessAndShutdown(t *testing.T) {
	fake := kubetest.NewFakeAPI()
	t.Cleanup(fake.Close)
	creds, err := kubetest.MakeCreds(t)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	t.Setenv("NODE_NAME", "w1")
	t.Setenv("POD_NAME", "controller-0")
	t.Setenv("POD_UID", "uid-0")
	t.Setenv("POD_NAMESPACE", "default")
	t.Setenv("SIMPLEK8S_API_TOKEN", "tok")
	t.Setenv("SIMPLEK8S_LOG_LEVEL", "error")

	oldArgs := os.Args
	defer func() { os.Args = oldArgs }()
	os.Args = []string{
		"simplek8s-controller",
		"-listen=" + addr,
		"-kube-apiserver=" + fake.Server.URL,
		"-creds-dir=" + creds.Dir,
	}

	done := make(chan struct{})
	go func() {
		main()
		close(done)
	}()

	deadline := time.Now().Add(5 * time.Second)
	client := &http.Client{Timeout: 200 * time.Millisecond}
	ready := false
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatal("main exited before /livez became ready")
		default:
		}
		resp, err := client.Get("http://" + addr + "/livez")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		<-done
		t.Fatal("/livez never became ready")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("signal SIGTERM: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("main did not exit after SIGTERM")
	}
}
