package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/kubetest"
)

func scriptClient(t *testing.T, url string) *kube.Client {
	t.Helper()
	creds, err := kubetest.MakeCreds(t)
	if err != nil {
		t.Fatal(err)
	}
	c, err := kube.New(kube.Config{
		Endpoint: url,
		CredsDir: creds.Dir,
		Sleep:    func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func writeLeaseJSON(w http.ResponseWriter, holder string, renew time.Time) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"metadata": map[string]any{
			"name":            LeaseName,
			"namespace":       "default",
			"resourceVersion": "1",
		},
		"spec": map[string]any{
			"holderIdentity": holder,
			"renewTime":      renew.UTC().Format(time.RFC3339Nano),
		},
	})
}

func writeStatus(w http.ResponseWriter, code int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind":    "Status",
		"status":  "Failure",
		"reason":  reason,
		"message": reason,
		"code":    code,
	})
}

func TestEngineNewDefaultsAndAccessors(t *testing.T) {
	fake := kubetest.NewFakeAPI()
	defer fake.Close()
	creds, err := kubetest.MakeCreds(t)
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(Config{
		APIEndpoint:    fake.Server.URL,
		CredsDir:       creds.Dir,
		LeaseNamespace: "default",
		LeaseName:      LeaseName,
		Identity:       "pod-a/uid-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if e.Kube() == nil || e.Leaser() == nil {
		t.Fatal("accessors must return wired components")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.cfg.Sleep(ctx, time.Hour); err == nil {
		t.Fatal("default sleep should honor canceled context")
	}
	if err := e.cfg.Sleep(context.Background(), 0); err != nil {
		t.Fatalf("default sleep zero duration: %v", err)
	}
}

func TestEngineNewInvalidEndpoint(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	if _, err := New(Config{}); err == nil {
		t.Fatal("want kube client build error")
	}
}

func TestEngineRunAndLocalTasks(t *testing.T) {
	fake := kubetest.NewFakeAPI()
	defer fake.Close()
	fake.SetNode("n1", nil, false, nil, "uid-n1")
	cl := newClock()
	e := newTestEngine(t, fake, cl, "pod-a/uid-a")
	var calls, sleeps int32
	e.RegisterLocal(func(context.Context) { atomic.AddInt32(&calls, 1) })
	e.cfg.Sleep = func(context.Context, time.Duration) error {
		if atomic.AddInt32(&sleeps, 1) == 2 {
			return context.Canceled
		}
		return nil
	}
	e.Run(context.Background())
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("local calls = %d, want 2", got)
	}
}

func TestEngineLoadConfigErrorKeepsSnapshot(t *testing.T) {
	fake := kubetest.NewFakeAPI()
	defer fake.Close()
	fake.SetNode("n1", nil, false, nil, "uid-n1")
	cl := newClock()
	e := newTestEngine(t, fake, cl, "pod-a/uid-a")
	fake.SetConfigMap("default", "simplek8s-controller", map[string]string{
		"reboots.max-concurrent": "4",
	})
	e.Cycle(context.Background())
	if got := e.FeatureConfig(); got.MaxConcurrentReboots != 4 {
		t.Fatalf("initial config = %+v", got)
	}
	fake.InjectFailure("/configmaps/simplek8s-controller", 6)
	e.Cycle(context.Background())
	if got := e.FeatureConfig(); got.MaxConcurrentReboots != 4 {
		t.Fatalf("config after read failure = %+v", got)
	}
}

func TestEngineFirstObservedStandby(t *testing.T) {
	fake := kubetest.NewFakeAPI()
	defer fake.Close()
	fake.SetNode("n1", nil, false, nil, "uid-n1")
	cl := newClock()
	ctx := context.Background()
	holder := newTestEngine(t, fake, cl, "pod-b/uid-b")
	holder.Cycle(ctx)
	standby := newTestEngine(t, fake, cl, "pod-a/uid-a")
	standby.Cycle(ctx)
	if standby.Leaser().Leader() {
		t.Fatal("standby must not believe it is leader")
	}
}

func TestEngineAnyRebootStateFalse(t *testing.T) {
	fake := kubetest.NewFakeAPI()
	defer fake.Close()
	fake.SetNode("n1", nil, false, nil, "uid-n1")
	cl := newClock()
	e := newTestEngine(t, fake, cl, "pod-a/uid-a")
	fake.InjectFailure("/leases/"+LeaseName, 6)
	e.Cycle(context.Background())
	if n := countReason(fake, "NoValidLeader"); n != 0 {
		t.Fatalf("NoValidLeader events = %d, want 0", n)
	}
}

func TestEngineEventCreationFailure(t *testing.T) {
	fake := kubetest.NewFakeAPI()
	defer fake.Close()
	cl := newClock()
	e := newTestEngine(t, fake, cl, "pod-a/uid-a")
	fake.InjectFailure("/events", 6)
	e.event("TestReason", "message", true)
	if got := len(fake.Events()); got != 0 {
		t.Fatalf("events = %d, want 0", got)
	}
}

func TestLeaseVerifyOwnership(t *testing.T) {
	fake := kubetest.NewFakeAPI()
	defer fake.Close()
	creds, err := kubetest.MakeCreds(t)
	if err != nil {
		t.Fatal(err)
	}
	c, err := fake.Client(creds.Dir)
	if err != nil {
		t.Fatal(err)
	}
	cl := newClock()
	ctx := context.Background()
	l := NewLeaser(c, "default", "verify-lease", "me/uid", cl.Now)
	if l.VerifyOwnership(ctx) {
		t.Fatal("absent lease must not verify")
	}
	le := &kube.Lease{}
	le.Metadata.Name = "verify-lease"
	le.Metadata.Namespace = "default"
	le.Spec.HolderIdentity = "me/uid"
	if err := c.CreateLease(ctx, le); err != nil {
		t.Fatal(err)
	}
	if !l.VerifyOwnership(ctx) {
		t.Fatal("own lease must verify")
	}
	got, err := c.GetLease(ctx, "default", "verify-lease")
	if err != nil {
		t.Fatal(err)
	}
	got.Spec.HolderIdentity = "other/uid"
	if err := c.UpdateLease(ctx, got); err != nil {
		t.Fatal(err)
	}
	if l.VerifyOwnership(ctx) {
		t.Fatal("foreign lease must not verify")
	}
}

func TestSyncAPIErrorNotLeaderBelief(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeStatus(w, http.StatusForbidden, "Forbidden")
	}))
	defer srv.Close()
	c := scriptClient(t, srv.URL)
	l := NewLeaser(c, "default", LeaseName, "me/uid", newClock().Now)
	if s := l.Sync(context.Background()); s != LeaseNoValidLeader {
		t.Fatalf("API error state = %v, want LeaseNoValidLeader", s)
	}
}

func TestSyncRenewNonConflictError(t *testing.T) {
	cl := newClock()
	now := cl.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeLeaseJSON(w, "me/uid", now)
			return
		}
		writeStatus(w, http.StatusForbidden, "Forbidden")
	}))
	defer srv.Close()
	c := scriptClient(t, srv.URL)
	l := NewLeaser(c, "default", LeaseName, "me/uid", cl.Now)
	if s := l.Sync(context.Background()); s != LeaseNoValidLeader {
		t.Fatalf("renew error state = %v, want LeaseNoValidLeader", s)
	}
}

func TestSyncRenewConflictClassifies(t *testing.T) {
	cl := newClock()
	now := cl.Now()
	var gets int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			atomic.AddInt32(&gets, 1)
			writeLeaseJSON(w, "me/uid", now)
			return
		}
		writeStatus(w, http.StatusConflict, "Conflict")
	}))
	defer srv.Close()
	c := scriptClient(t, srv.URL)
	l := NewLeaser(c, "default", LeaseName, "me/uid", cl.Now)
	if s := l.Sync(context.Background()); s != LeaseLeader {
		t.Fatalf("renew conflict state = %v, want LeaseLeader", s)
	}
	if got := atomic.LoadInt32(&gets); got != 2 {
		t.Fatalf("lease GETs = %d, want 2", got)
	}
}

func TestSyncForeignNonConflictError(t *testing.T) {
	cl := newClock()
	stale := cl.Now().Add(-LeaseStaleAfter - time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeLeaseJSON(w, "other/uid", stale)
			return
		}
		writeStatus(w, http.StatusForbidden, "Forbidden")
	}))
	defer srv.Close()
	c := scriptClient(t, srv.URL)
	l := NewLeaser(c, "default", LeaseName, "me/uid", cl.Now)
	if s := l.Sync(context.Background()); s != LeaseNoValidLeader {
		t.Fatalf("foreign takeover error state = %v", s)
	}
}

func TestSyncForeignConflictClassifies(t *testing.T) {
	cl := newClock()
	stale := cl.Now().Add(-LeaseStaleAfter - time.Second)
	var gets int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			atomic.AddInt32(&gets, 1)
			writeLeaseJSON(w, "other/uid", stale)
			return
		}
		writeStatus(w, http.StatusConflict, "Conflict")
	}))
	defer srv.Close()
	c := scriptClient(t, srv.URL)
	l := NewLeaser(c, "default", LeaseName, "me/uid", cl.Now)
	if s := l.Sync(context.Background()); s != LeaseNoValidLeader {
		t.Fatalf("foreign conflict state = %v", s)
	}
	if got := atomic.LoadInt32(&gets); got != 2 {
		t.Fatalf("lease GETs = %d, want 2", got)
	}
}

func TestSyncCreateNonConflictError(t *testing.T) {
	cl := newClock()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeStatus(w, http.StatusNotFound, "NotFound")
			return
		}
		writeStatus(w, http.StatusForbidden, "Forbidden")
	}))
	defer srv.Close()
	c := scriptClient(t, srv.URL)
	l := NewLeaser(c, "default", LeaseName, "me/uid", cl.Now)
	if s := l.Sync(context.Background()); s != LeaseNoValidLeader {
		t.Fatalf("create error state = %v", s)
	}
}

func TestSyncCreateConflictClassifiesMissingLease(t *testing.T) {
	cl := newClock()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeStatus(w, http.StatusNotFound, "NotFound")
			return
		}
		writeStatus(w, http.StatusConflict, "Conflict")
	}))
	defer srv.Close()
	c := scriptClient(t, srv.URL)
	l := NewLeaser(c, "default", LeaseName, "me/uid", cl.Now)
	if s := l.Sync(context.Background()); s != LeaseNoValidLeader {
		t.Fatalf("create conflict state = %v", s)
	}
}

func TestClassifyForeignFresh(t *testing.T) {
	fake := kubetest.NewFakeAPI()
	defer fake.Close()
	creds, err := kubetest.MakeCreds(t)
	if err != nil {
		t.Fatal(err)
	}
	c, err := fake.Client(creds.Dir)
	if err != nil {
		t.Fatal(err)
	}
	cl := newClock()
	now := cl.Now()
	ctx := context.Background()
	renew := kube.MicroTime(now)
	le := &kube.Lease{}
	le.Metadata.Name = "classify-lease"
	le.Metadata.Namespace = "default"
	le.Spec.HolderIdentity = "other/uid"
	le.Spec.RenewTime = &renew
	if err := c.CreateLease(ctx, le); err != nil {
		t.Fatal(err)
	}
	l := NewLeaser(c, "default", "classify-lease", "me/uid", cl.Now)
	if s := l.classify(ctx, now); s != LeaseNotLeader {
		t.Fatalf("classify foreign fresh = %v, want LeaseNotLeader", s)
	}
}
