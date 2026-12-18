package kube

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("read failed")
}

func clientWithoutToken(t *testing.T, endpoint string) *Client {
	t.Helper()
	d := t.TempDir()
	if err := os.WriteFile(d+"/ca.crt", []byte(testCAPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{
		Endpoint: endpoint,
		CredsDir: d,
		Sleep:    func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewEndpointFromEnv(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "6443")
	c, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if c.cfg.Endpoint != "https://10.0.0.1:6443" {
		t.Fatalf("endpoint = %q", c.cfg.Endpoint)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.cfg.Sleep(ctx, time.Hour); err == nil {
		t.Fatal("default sleep should honor canceled context")
	}
	if err := c.cfg.Sleep(context.Background(), 0); err != nil {
		t.Fatalf("default sleep zero duration: %v", err)
	}
}

func TestNewEndpointMissingEnv(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	if _, err := New(Config{}); err == nil {
		t.Fatal("want missing endpoint error")
	}
}

func TestNewCAErrors(t *testing.T) {
	d := t.TempDir()
	if _, err := New(Config{Endpoint: "https://example.invalid", CredsDir: d}); err == nil {
		t.Fatal("want missing CA error")
	}
	if err := os.WriteFile(d+"/ca.crt", []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Endpoint: "https://example.invalid", CredsDir: d}); err == nil {
		t.Fatal("want invalid CA error")
	}
}

func TestStatusErrorHelpers(t *testing.T) {
	se := &StatusError{Code: 404, Reason: "NotFound", Message: "missing"}
	if got := se.Error(); !strings.Contains(got, "404") || !strings.Contains(got, "NotFound") {
		t.Fatalf("StatusError.Error() = %q", got)
	}
	other := errors.New("other")
	if IsNotFound(other) || IsConflict(other) || IsTooManyRequests(other) {
		t.Fatal("plain error must not match status predicates")
	}
	wrapped := fmt.Errorf("wrapped: %w", &StatusError{Code: 409})
	if !IsConflict(wrapped) || IsNotFound(wrapped) {
		t.Fatal("wrapped status error mismatch")
	}
}

func TestDoMarshalAndTransportErrors(t *testing.T) {
	c := newClientAt(t, "http://127.0.0.1:1", func(context.Context, time.Duration) error { return nil })
	if err := c.Do(context.Background(), http.MethodPost, "/x", nil, func() {}, nil, doOpts{MaxAttempts: 1}); err == nil {
		t.Fatal("want body marshal error")
	}
	c.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})}
	if err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil, nil, doOpts{MaxAttempts: 1}); err == nil {
		t.Fatal("want transport error")
	} else if !strings.Contains(err.Error(), "dial failed") {
		t.Fatalf("transport error = %v", err)
	}
}

func TestDoSleepErrorAndExhaustedRetries(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(503)
		w.Write([]byte(`{"reason":"ServiceUnavailable","message":"down"}`))
	}))
	defer srv.Close()
	ctx := context.Background()

	sleepErr := errors.New("sleep failed")
	c := newClientAt(t, srv.URL, func(context.Context, time.Duration) error { return sleepErr })
	if err := c.Do(ctx, http.MethodGet, "/x", nil, nil, nil, doOpts{MaxAttempts: 2}); !errors.Is(err, sleepErr) {
		t.Fatalf("sleep error = %v", err)
	}

	c2 := newClientAt(t, srv.URL, func(context.Context, time.Duration) error { return nil })
	err := c2.Do(ctx, http.MethodGet, "/x", nil, nil, nil, doOpts{MaxAttempts: 2})
	if statusError(err) == nil || statusError(err).Code != 503 {
		t.Fatalf("exhausted retries: got %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
}

func TestTokenErrorAndBuildRequestErrors(t *testing.T) {
	c := clientWithoutToken(t, "http://127.0.0.1:1")
	if err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil, nil, doOpts{MaxAttempts: 1}); err == nil ||
		!strings.Contains(err.Error(), "reading token") {
		t.Fatalf("token error = %v", err)
	}

	good := newClientAt(t, "http://127.0.0.1:1", func(context.Context, time.Duration) error { return nil })
	if _, err := good.buildRequest(context.Background(), http.MethodGet, "/bad\npath", nil, nil); err == nil {
		t.Fatal("want request construction error")
	}
}

func TestAttemptBodyReadAndDecodeErrors(t *testing.T) {
	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{not-json`))
	}))
	defer badJSON.Close()
	c := newClientAt(t, badJSON.URL, func(context.Context, time.Duration) error { return nil })
	var out Node
	if err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil, &out, doOpts{MaxAttempts: 1}); err == nil ||
		!strings.Contains(err.Error(), "decoding") {
		t.Fatalf("decode error = %v", err)
	}

	c.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(failingReader{}),
		}, nil
	})}
	if err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil, nil, doOpts{MaxAttempts: 1}); err == nil ||
		!strings.Contains(err.Error(), "read failed") {
		t.Fatalf("body read error = %v", err)
	}
}

func TestPatchNodeMarshalAndTokenErrors(t *testing.T) {
	c := newClientAt(t, "http://127.0.0.1:1", func(context.Context, time.Duration) error { return nil })
	if err := c.PatchNode(context.Background(), "n1", map[string]any{"bad": func() {}}); err == nil {
		t.Fatal("want patch marshal error")
	}
	noToken := clientWithoutToken(t, "http://127.0.0.1:1")
	if err := noToken.PatchNode(context.Background(), "n1", map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), "reading token") {
		t.Fatalf("patch token error = %v", err)
	}
}

func TestPatchRawRequestTransportReadAndOutputErrors(t *testing.T) {
	ctx := context.Background()
	c := newClientAt(t, "http://127.0.0.1:1", func(context.Context, time.Duration) error { return nil })
	if err := c.patchRaw(ctx, "/bad\npath", []byte(`{}`), nil); err == nil {
		t.Fatal("want patch request error")
	}

	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	closedClient := newClientAt(t, closedURL, func(context.Context, time.Duration) error { return nil })
	if err := closedClient.PatchNode(ctx, "n1", map[string]any{}); err == nil {
		t.Fatal("want patch transport error")
	}

	c.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(failingReader{}),
		}, nil
	})}
	if err := c.PatchNode(ctx, "n1", map[string]any{}); err == nil {
		t.Fatal("want patch read error")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"metadata":{"name":"n1"}}`))
	}))
	defer srv.Close()
	ok := newClientAt(t, srv.URL, func(context.Context, time.Duration) error { return nil })
	var node Node
	if err := ok.patchRaw(ctx, "/api/v1/nodes/n1", []byte(`{}`), &node); err != nil {
		t.Fatalf("patchRaw out: %v", err)
	}
	if node.Metadata.Name != "n1" {
		t.Fatalf("patched node name = %q", node.Metadata.Name)
	}
}

func TestListPodsAndPDBs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pods") {
			w.Write([]byte(`{"metadata":{},"items":[{"metadata":{"name":"p1"},"status":{"phase":"Running"}}]}`))
			return
		}
		w.Write([]byte(`{"metadata":{},"items":[{"metadata":{"name":"pdb1"},"status":{"disruptionsAllowed":2}}]}`))
	}))
	defer srv.Close()
	c := newClientAt(t, srv.URL, func(context.Context, time.Duration) error { return nil })
	pods, err := c.ListPods(context.Background())
	if err != nil || len(pods) != 1 || pods[0].Metadata.Name != "p1" {
		t.Fatalf("ListPods = %v, %v", pods, err)
	}
	pdbs, err := c.ListPDBs(context.Background())
	if err != nil || len(pdbs) != 1 || pdbs[0].Metadata.Name != "pdb1" {
		t.Fatalf("ListPDBs = %v, %v", pdbs, err)
	}
}

func TestListAllNotFoundAndAddError(t *testing.T) {
	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		w.Write([]byte(`{"reason":"NotFound","message":"missing"}`))
	}))
	defer notFound.Close()
	c := newClientAt(t, notFound.URL, func(context.Context, time.Duration) error { return nil })
	if _, err := c.ListNodes(context.Background()); !IsNotFound(err) {
		t.Fatalf("ListNodes 404 = %v", err)
	}

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"metadata":{},"items":[]}`))
	}))
	defer empty.Close()
	c2 := newClientAt(t, empty.URL, func(context.Context, time.Duration) error { return nil })
	addErr := errors.New("add failed")
	err := c2.listAll(context.Background(), "/api/v1/nodes", func(any) (string, error) {
		return "", addErr
	})
	if !errors.Is(err, addErr) {
		t.Fatalf("listAll add error = %v", err)
	}
}

func TestConfigMapNodeAndPodVerbs(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.Write([]byte(`{"metadata":{"name":"cm1","namespace":"ns"},"data":{"k":"v"}}`))
	}))
	defer srv.Close()
	c := newClientAt(t, srv.URL, func(context.Context, time.Duration) error { return nil })
	ctx := context.Background()

	cm, err := c.GetConfigMap(ctx, "ns", "cm1")
	if err != nil || cm.Data["k"] != "v" {
		t.Fatalf("GetConfigMap = %v, %v", cm, err)
	}
	if err := c.DeleteConfigMap(ctx, "ns", "cm1"); err != nil {
		t.Fatalf("DeleteConfigMap: %v", err)
	}
	if gotMethod != http.MethodDelete || !strings.HasSuffix(gotPath, "/configmaps/cm1") {
		t.Fatalf("delete configmap request = %s %s", gotMethod, gotPath)
	}
	if err := c.DeletePod(ctx, "ns", "p1"); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	if gotMethod != http.MethodDelete || !strings.HasSuffix(gotPath, "/pods/p1") {
		t.Fatalf("delete pod request = %s %s", gotMethod, gotPath)
	}
	node, err := c.GetNode(ctx, "n1")
	if err != nil || node == nil {
		t.Fatalf("GetNode = %v, %v", node, err)
	}
}

func TestGetConfigMapAndNodeErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		w.Write([]byte(`{"reason":"NotFound","message":"missing"}`))
	}))
	defer srv.Close()
	c := newClientAt(t, srv.URL, func(context.Context, time.Duration) error { return nil })
	ctx := context.Background()
	if _, err := c.GetConfigMap(ctx, "ns", "cm1"); !IsNotFound(err) {
		t.Fatalf("GetConfigMap 404 = %v", err)
	}
	if _, err := c.GetNode(ctx, "n1"); !IsNotFound(err) {
		t.Fatalf("GetNode 404 = %v", err)
	}
}
