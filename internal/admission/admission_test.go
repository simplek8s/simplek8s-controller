package admission

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/config"
	"github.com/simplek8s/simplek8s-controller/internal/cron"
	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/kubetest"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

type harness struct {
	t    *testing.T
	fake *kubetest.FakeAPI
	kc   *kube.Client
	feat config.Config
	now  time.Time
	a    *Admitter
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	fake := kubetest.NewFakeAPI()
	t.Cleanup(fake.Close)
	creds, err := kubetest.MakeCreds(t)
	if err != nil {
		t.Fatal(err)
	}
	kc, err := fake.Client(creds.Dir)
	if err != nil {
		t.Fatal(err)
	}
	feat := config.Defaults()
	open, err := cron.Parse("@every 1m")
	if err != nil {
		t.Fatal(err)
	}
	feat.RebootWindows = []cron.Schedule{open}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	a := New(Config{
		Kube:         kc,
		PodNamespace: "default",
		PodSelector:  map[string]string{"app": "simplek8s-controller"},
		Features:     func() config.Config { return feat },
		Now:          func() time.Time { return now },
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return &harness{t: t, fake: fake, kc: kc, feat: feat, now: now, a: a}
}

func (h *harness) node(name string) {
	h.fake.SetNode(name, nil, false, nil, "uid-"+name)
	h.controllerPod(name)
}

func (h *harness) controllerPod(name string) {
	h.fake.AddPod(&kubetest.Pod{
		Name: "skc-" + name, Namespace: "default", NodeName: name,
		Phase: "Running", Labels: map[string]string{"app": "simplek8s-controller"},
	})
}

func TestAdmitChecks(t *testing.T) {
	ctx := context.Background()

	t.Run("no windows configured", func(t *testing.T) {
		h := newHarness(t)
		h.node("w1")
		h.feat.RebootWindows = nil
		h.a.cfg.Features = func() config.Config { return h.feat }
		code, reason := h.a.Admit(ctx, "w1", Options{Now: h.now})
		if code != 422 || !strings.Contains(reason, "NoWindowsConfigured") {
			t.Fatalf("Admit = %d %q, want 422 NoWindowsConfigured", code, reason)
		}
		if code, reason := h.a.Admit(ctx, "w1", Options{Force: true, Now: h.now}); code != 0 {
			t.Fatalf("forced Admit = %d %q, want success", code, reason)
		}
	})

	t.Run("unknown node", func(t *testing.T) {
		h := newHarness(t)
		if code, _ := h.a.Admit(ctx, "missing", Options{Now: h.now}); code != 404 {
			t.Fatalf("code = %d, want 404", code)
		}
	})

	t.Run("node not ready", func(t *testing.T) {
		h := newHarness(t)
		h.node("w1")
		h.fake.SetNodeReady("w1", false)
		if code, _ := h.a.Admit(ctx, "w1", Options{Now: h.now}); code != 422 {
			t.Fatalf("code = %d, want 422", code)
		}
	})

	t.Run("no controller pod", func(t *testing.T) {
		h := newHarness(t)
		h.node("w1")
		h.fake.RemovePod("default", "skc-w1")
		if code, _ := h.a.Admit(ctx, "w1", Options{Now: h.now}); code != 422 {
			t.Fatalf("code = %d, want 422", code)
		}
	})

	t.Run("state not re-requestable", func(t *testing.T) {
		h := newHarness(t)
		h.fake.SetNode("w1", map[string]string{
			nodestate.AnnState: nodestate.StateValue(nodestate.Draining, h.now),
		}, false, nil, "uid-w1")
		h.controllerPod("w1")
		code, reason := h.a.Admit(ctx, "w1", Options{Now: h.now})
		if code != 409 || !strings.Contains(reason, "draining") {
			t.Fatalf("Admit = %d %q, want 409 draining", code, reason)
		}
		h.fake.SetNode("w2", map[string]string{
			nodestate.AnnState: `{"state":`,
		}, false, nil, "uid-w2")
		h.controllerPod("w2")
		code, reason = h.a.Admit(ctx, "w2", Options{Now: h.now})
		if code != 409 || !strings.Contains(reason, "corrupt") {
			t.Fatalf("Admit = %d %q, want 409 corrupt", code, reason)
		}
	})
}

func setupAdmitHappyPath(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.fake.SetNode("w1", map[string]string{
		nodestate.AnnState:    nodestate.StateValue(nodestate.Completed, h.now.Add(-time.Hour)),
		nodestate.AnnExec:     `{"issuedAt":"` + h.now.Add(-time.Hour).Format(time.RFC3339) + `","bootId":"abc","attempt":1,"executorPodUID":"p1"}`,
		nodestate.AnnStatus:   `{"error":"old"}`,
		nodestate.AnnSchedule: "now",
	}, false, nil, "uid-w1")
	h.controllerPod("w1")
	return h
}

func TestAdmitHappyPath(t *testing.T) {
	ctx := context.Background()
	h := setupAdmitHappyPath(t)
	code, reason := h.a.Admit(ctx, "w1", Options{
		Force: true,
		By:    "user",
		Now:   h.now,
		Prepare: func(fresh *kube.Node) (map[string]any, bool) {
			if fresh.Metadata.Annotations[nodestate.AnnSchedule] != "now" {
				return nil, false
			}
			return map[string]any{nodestate.AnnSchedule: nil}, true
		},
	})
	if code != 0 || reason != "" {
		t.Fatalf("Admit = %d %q, want success", code, reason)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "" {
		t.Fatalf("reboot-at = %q, want removed", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnExec); got != "" {
		t.Fatalf("stale exec = %q, want cleared", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnStatus); got != "" {
		t.Fatalf("stale status = %q, want cleared", got)
	}
	var st struct {
		State string `json:"state"`
		Since string `json:"since"`
	}
	if err := json.Unmarshal([]byte(h.fake.NodeAnnotation("w1", nodestate.AnnState)), &st); err != nil {
		t.Fatal(err)
	}
	if st.State != "requested" || st.Since != h.now.UTC().Format(time.RFC3339) {
		t.Fatalf("state = %+v", st)
	}
	var req struct {
		ID    string `json:"id"`
		By    string `json:"by"`
		Force bool   `json:"force"`
	}
	if err := json.Unmarshal([]byte(h.fake.NodeAnnotation("w1", nodestate.AnnRequest)), &req); err != nil {
		t.Fatal(err)
	}
	if req.ID == "" || req.By != "user" || !req.Force {
		t.Fatalf("request = %+v", req)
	}
}

func TestAdmitPrepareAbort(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.node("w2")
	// Prepare returning ok=false aborts admission without writing.
	code, reason := h.a.Admit(ctx, "w2", Options{
		Now: h.now,
		Prepare: func(*kube.Node) (map[string]any, bool) {
			return nil, false
		},
	})
	if code != 409 || reason != "state changed during admission" {
		t.Fatalf("aborted Admit = %d %q, want 409", code, reason)
	}
	if got := h.fake.NodeAnnotation("w2", nodestate.AnnState); got != "" {
		t.Fatalf("aborted admission wrote state %q", got)
	}
}

func TestAdmitUnreachable(t *testing.T) {
	h := newHarness(t)
	h.node("w1")
	h.fake.Close()
	if code, reason := h.a.Admit(context.Background(), "w1", Options{Now: h.now}); code != 503 || reason != "API server unreachable" {
		t.Fatalf("Admit = %d %q, want 503", code, reason)
	}
}

func TestNewDefaults(t *testing.T) {
	fake := kubetest.NewFakeAPI()
	t.Cleanup(fake.Close)
	creds, err := kubetest.MakeCreds(t)
	if err != nil {
		t.Fatal(err)
	}
	kc, err := fake.Client(creds.Dir)
	if err != nil {
		t.Fatal(err)
	}
	a := New(Config{Kube: kc})
	if a.cfg.Now == nil || a.cfg.Log == nil || a.cfg.Features == nil {
		t.Fatal("New defaults incomplete")
	}
}
