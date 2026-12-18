package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/config"
	"github.com/simplek8s/simplek8s-controller/internal/cron"
	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/kubetest"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

type proxyHook func(fake *kubetest.FakeAPI, method, path string, w http.ResponseWriter) bool

func proxyStatus(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(`{"kind":"Status","status":"Failure","reason":"Injected","message":"injected failure"}`))
}

// newProxyHarness builds the API test harness with a method/path-aware
// proxy in front of the fake API server, so tests can fail one verb
// without disturbing the others or relying on timing.
func newProxyHarness(t *testing.T, hook proxyHook) *harness {
	t.Helper()
	fake := kubetest.NewFakeAPI()
	t.Cleanup(fake.Close)
	creds, err := kubetest.MakeCreds(t)
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(fake.Server.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hook != nil && hook(fake, r.Method, r.URL.Path, w) {
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)

	kc, err := kube.New(kube.Config{
		Endpoint: front.URL,
		CredsDir: creds.Dir,
		Sleep:    func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h := &harness{t: t, fake: fake, kc: kc, now: now, feat: config.Defaults()}
	open, err := cron.Parse("@every 1m")
	if err != nil {
		t.Fatal(err)
	}
	h.feat.RebootWindows = []cron.Schedule{open}
	h.feat.RebootWindowGrace = 5 * time.Minute
	srv := New(Config{
		Kube:         kc,
		PodNamespace: "default",
		PodSelector:  map[string]string{"app": "simplek8s-controller"},
		Now:          func() time.Time { return now },
		Features:     func() config.Config { return h.feat },
	}, testToken)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	h.server = ts
	return h
}

func TestPostEmptyNodeName(t *testing.T) {
	h := newHarness(t)
	h.node("w1")
	if code, _ := h.postReboots([]byte(`{"nodes":[""]}`)); code != http.StatusBadRequest {
		t.Fatalf("empty node name: got %d, want 400", code)
	}
}

func TestPostControllerPodChecks(t *testing.T) {
	h := newHarness(t)
	h.fake.SetNode("w1", nil, false, nil, "uid-w1") // wrong namespace pod only
	h.fake.AddPod(&kubetest.Pod{
		Name: "c1", Namespace: "other", NodeName: "w1", Phase: "Running",
		Labels: map[string]string{"app": "simplek8s-controller"},
	})
	h.fake.SetNode("w2", nil, false, nil, "uid-w2") // wrong labels pod only
	h.fake.AddPod(&kubetest.Pod{
		Name: "c2", Namespace: "default", NodeName: "w2", Phase: "Running",
		Labels: map[string]string{"app": "other"},
	})
	h.fake.SetNode("w3", nil, false, nil, "uid-w3") // pending controller pod only
	h.fake.AddPod(&kubetest.Pod{
		Name: "c3", Namespace: "default", NodeName: "w3", Phase: "Pending",
		Labels: map[string]string{"app": "simplek8s-controller"},
	})
	code, resp := h.postReboots([]byte(`{"nodes":["w1","w2","w3"]}`))
	if code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", code)
	}
	if len(resp.Accepted) != 0 || len(resp.Rejected) != 3 {
		t.Fatalf("resp = %+v, want 3 rejected", resp)
	}
	for _, rj := range resp.Rejected {
		if rj.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s code = %d, want 422", rj.Node, rj.Code)
		}
	}
}

func TestGetEntryConfirmedAt(t *testing.T) {
	h := newHarness(t)
	confirmed := h.now.Add(time.Minute)
	h.fake.SetNode("w1", map[string]string{
		nodestate.AnnState: nodestate.StateValue(nodestate.Completed, h.now),
		nodestate.AnnExec: nodestate.ExecValue(nodestate.ExecInfo{
			IssuedAt: h.now, BootID: "boot-1", Attempt: 1,
			ExecutorPodUID: "uid-w1", ConfirmedAt: &confirmed,
		}),
	}, false, nil, "uid-w1")
	code, body := h.do(http.MethodGet, "/api/v1/reboots/w1", testToken, nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	var e Entry
	if err := json.Unmarshal(marshal(body), &e); err != nil {
		t.Fatal(err)
	}
	if e.ConfirmedAt != confirmed.UTC().Format(time.RFC3339) {
		t.Fatalf("ConfirmedAt = %q, want %q", e.ConfirmedAt, confirmed.UTC().Format(time.RFC3339))
	}
}

func TestListFailuresAndStarFailure(t *testing.T) {
	h := newProxyHarness(t, func(_ *kubetest.FakeAPI, method, path string, w http.ResponseWriter) bool {
		if method == http.MethodGet && path == "/api/v1/nodes" {
			proxyStatus(w, http.StatusBadRequest)
			return true
		}
		return false
	})
	h.node("w1")
	if code, _ := h.do(http.MethodGet, "/api/v1/reboots", testToken, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("list with node list failure: got %d, want 503", code)
	}
	if code, _ := h.postReboots([]byte(`{"nodes":["*"]}`)); code != http.StatusServiceUnavailable {
		t.Fatalf("star POST with node list failure: got %d, want 503", code)
	}
}

func TestControllerPodListError(t *testing.T) {
	h := newProxyHarness(t, func(_ *kubetest.FakeAPI, method, path string, w http.ResponseWriter) bool {
		if method == http.MethodGet && path == "/api/v1/pods" {
			proxyStatus(w, http.StatusBadRequest)
			return true
		}
		return false
	})
	h.node("w1")
	code, resp := h.postReboots([]byte(`{"nodes":["w1"]}`))
	if code != http.StatusAccepted || len(resp.Rejected) != 1 {
		t.Fatalf("status=%d resp=%+v, want 202 with one rejection", code, resp)
	}
	if resp.Rejected[0].Code != http.StatusUnprocessableEntity {
		t.Fatalf("rejected code = %d, want 422", resp.Rejected[0].Code)
	}
}

func TestAdmitStateChangedDuringAdmission(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h := newProxyHarness(t, func(fake *kubetest.FakeAPI, method, path string, w http.ResponseWriter) bool {
		if method == http.MethodGet && path == "/api/v1/pods" {
			// Mutate the node after the initial admission read but before
			// the conditional transition patch.
			fake.SetNode("w1", map[string]string{
				nodestate.AnnState: nodestate.StateValue(nodestate.Draining, at),
			}, false, nil, "uid-w1")
		}
		return false
	})
	h.node("w1")
	code, resp := h.postReboots([]byte(`{"nodes":["w1"]}`))
	if code != http.StatusAccepted || len(resp.Rejected) != 1 {
		t.Fatalf("status=%d resp=%+v, want 202 with one rejection", code, resp)
	}
	if resp.Rejected[0].Code != http.StatusConflict {
		t.Fatalf("rejected code = %d, want 409", resp.Rejected[0].Code)
	}
}

func TestAdmitPatchError(t *testing.T) {
	h := newProxyHarness(t, func(_ *kubetest.FakeAPI, method, path string, w http.ResponseWriter) bool {
		if method == http.MethodPatch && path == "/api/v1/nodes/w1" {
			proxyStatus(w, http.StatusInternalServerError)
			return true
		}
		return false
	})
	h.node("w1")
	code, resp := h.postReboots([]byte(`{"nodes":["w1"]}`))
	if code != http.StatusAccepted || len(resp.Rejected) != 1 {
		t.Fatalf("status=%d resp=%+v, want 202 with one rejection", code, resp)
	}
	if resp.Rejected[0].Code != http.StatusServiceUnavailable {
		t.Fatalf("rejected code = %d, want 503", resp.Rejected[0].Code)
	}
}

func TestDeleteGetNodeError(t *testing.T) {
	h := newProxyHarness(t, func(_ *kubetest.FakeAPI, method, path string, w http.ResponseWriter) bool {
		if method == http.MethodGet && path == "/api/v1/nodes/w1" {
			proxyStatus(w, http.StatusBadRequest)
			return true
		}
		return false
	})
	if code, _ := h.do(http.MethodDelete, "/api/v1/reboots/w1", testToken, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("delete with node GET error: got %d, want 503", code)
	}
}

func TestDeletePatchConflictExhaustsRetries(t *testing.T) {
	h := newProxyHarness(t, func(_ *kubetest.FakeAPI, method, path string, w http.ResponseWriter) bool {
		if method == http.MethodPatch && path == "/api/v1/nodes/w1" {
			proxyStatus(w, http.StatusConflict)
			return true
		}
		return false
	})
	h.fake.SetNode("w1", map[string]string{
		nodestate.AnnState: nodestate.StateValue(nodestate.Requested, h.now),
	}, false, nil, "uid-w1")
	if code, _ := h.do(http.MethodDelete, "/api/v1/reboots/w1", testToken, nil); code != http.StatusConflict {
		t.Fatalf("delete with persistent conflicts: got %d, want 409", code)
	}
}

func TestDeletePatchNonConflictError(t *testing.T) {
	h := newProxyHarness(t, func(_ *kubetest.FakeAPI, method, path string, w http.ResponseWriter) bool {
		if method == http.MethodPatch && path == "/api/v1/nodes/w1" {
			proxyStatus(w, http.StatusBadRequest)
			return true
		}
		return false
	})
	h.fake.SetNode("w1", map[string]string{
		nodestate.AnnState: nodestate.StateValue(nodestate.Requested, h.now),
	}, false, nil, "uid-w1")
	if code, _ := h.do(http.MethodDelete, "/api/v1/reboots/w1", testToken, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("delete with patch error: got %d, want 503", code)
	}
}
