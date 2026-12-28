package reboot

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

// annotate merge-patches one annotation onto an existing node, preserving
// the rest of its annotations.
func (h *harness) annotate(name, key string, value any) {
	h.t.Helper()
	n, err := h.f.kube.GetNode(h.ctx(), name)
	if err != nil {
		h.t.Fatal(err)
	}
	patch := map[string]any{
		"metadata": map[string]any{
			"resourceVersion": n.Metadata.ResourceVersion,
			"annotations":     map[string]any{key: value},
		},
	}
	if err := h.f.kube.PatchNode(h.ctx(), name, patch); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) eventType(reason string) string {
	for _, e := range h.fake.Events() {
		if e["reason"] == reason {
			s, _ := e["type"].(string)
			return s
		}
	}
	return ""
}

func TestScheduledRebootNow(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	h.controllerPod("w1")
	h.annotate("w1", nodestate.AnnSchedule, "now")
	h.leader()

	var mu sync.Mutex
	var bodies []string
	h.fake.TraceBody = func(path string, body []byte) {
		if path == "/api/v1/nodes/w1" {
			mu.Lock()
			bodies = append(bodies, string(body))
			mu.Unlock()
		}
	}
	h.orch()

	if got := h.stateOf("w1"); got != nodestate.Draining {
		t.Fatalf("state = %q, want draining", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "" {
		t.Fatalf("reboot-at = %q, want removed", got)
	}
	st := h.st("w1")
	if st.Request == nil || st.Request.By != "reboot-at" || st.Request.Force {
		t.Fatalf("request = %+v, want by=reboot-at force=false", st.Request)
	}
	// The schedule removal and lifecycle admission are one conditional patch.
	mu.Lock()
	defer mu.Unlock()
	for _, b := range bodies {
		if strings.Contains(b, `"simplek8s.org/reboot-at":null`) &&
			strings.Contains(b, `"simplek8s.org/reboot-state"`) {
			return
		}
	}
	t.Fatalf("no admission patch removed reboot-at atomically; bodies=%v", bodies)
}

func TestScheduledRebootFuture(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	h.controllerPod("w1")
	at := h.cl.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	h.annotate("w1", nodestate.AnnSchedule, at)
	h.leader()
	h.orch()
	if got := h.stateOf("w1"); got != "" {
		t.Fatalf("future schedule admitted early: state = %q", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != at {
		t.Fatalf("reboot-at = %q, want %q", got, at)
	}
	if n := h.eventCount("RebootAtHeld"); n != 0 {
		t.Fatalf("RebootAtHeld events = %d, want 0 before due", n)
	}

	h.cl.Advance(time.Hour)
	h.orch()
	if got := h.stateOf("w1"); got != nodestate.Draining {
		t.Fatalf("state = %q, want draining once due", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "" {
		t.Fatalf("reboot-at = %q, want removed after admission", got)
	}
}

func TestScheduledRebootInvalid(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	h.controllerPod("w1")
	h.annotate("w1", nodestate.AnnSchedule, "tomorrow")
	h.leader()
	h.orch()
	h.orch()
	if got := h.stateOf("w1"); got != "" {
		t.Fatalf("invalid schedule admitted: state = %q", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "tomorrow" {
		t.Fatalf("reboot-at = %q, want kept", got)
	}
	if n := h.eventCount("RebootAtInvalid"); n != 1 {
		t.Fatalf("RebootAtInvalid events = %d, want 1 (rate-limited)", n)
	}
	if typ := h.eventType("RebootAtInvalid"); typ != "Warning" {
		t.Fatalf("RebootAtInvalid type = %q, want Warning", typ)
	}
}

func TestScheduledRebootHeldUntilReady(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	h.controllerPod("w1")
	h.fake.SetNodeReady("w1", false)
	h.annotate("w1", nodestate.AnnSchedule, "now")
	h.leader()
	h.orch()
	h.orch()
	if got := h.stateOf("w1"); got != "" {
		t.Fatalf("schedule admitted while NotReady: state = %q", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "now" {
		t.Fatalf("reboot-at = %q, want kept while held", got)
	}
	if n := h.eventCount("RebootAtHeld"); n != 1 {
		t.Fatalf("RebootAtHeld events = %d, want 1", n)
	}

	h.fake.SetNodeReady("w1", true)
	h.orch()
	if got := h.stateOf("w1"); got != nodestate.Draining {
		t.Fatalf("state = %q, want draining once Ready", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "" {
		t.Fatalf("reboot-at = %q, want removed after admission", got)
	}
}

func TestScheduledRebootHeldWhileStateNotReRequestable(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	h.controllerPod("w1")
	h.request("w1", false)
	h.annotate("w1", nodestate.AnnSchedule, "now")
	h.leader()
	h.orch()
	if got := h.stateOf("w1"); got != nodestate.Draining {
		t.Fatalf("state = %q, want draining (existing request)", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "now" {
		t.Fatalf("reboot-at = %q, want kept while state is not re-requestable", got)
	}
	if h.eventCount("RebootAtHeld") != 1 {
		t.Fatal("missing RebootAtHeld event")
	}
	st := h.st("w1")
	if st.Request == nil || st.Request.By != "test" {
		t.Fatalf("request = %+v, want existing request untouched", st.Request)
	}
}

func TestScheduledRebootForceBypassesWindows(t *testing.T) {
	h := newHarness(t, harnessOpts{windows: "[]"})
	h.node("w1")
	h.controllerPod("w1")
	h.annotate("w1", nodestate.AnnScheduleForce, "now")
	h.leader()

	var mu sync.Mutex
	var bodies []string
	h.fake.TraceBody = func(path string, body []byte) {
		if path == "/api/v1/nodes/w1" {
			mu.Lock()
			bodies = append(bodies, string(body))
			mu.Unlock()
		}
	}
	h.orch()

	if got := h.stateOf("w1"); got != nodestate.Draining {
		t.Fatalf("state = %q, want draining", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnScheduleForce); got != "" {
		t.Fatalf("reboot-at-force = %q, want removed", got)
	}
	st := h.st("w1")
	if st.Request == nil || st.Request.By != "reboot-at-force" || !st.Request.Force {
		t.Fatalf("request = %+v, want by=reboot-at-force force=true", st.Request)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, b := range bodies {
		if strings.Contains(b, `"simplek8s.org/reboot-at":null`) &&
			strings.Contains(b, `"simplek8s.org/reboot-at-force":null`) &&
			strings.Contains(b, `"simplek8s.org/reboot-state"`) {
			return
		}
	}
	t.Fatalf("no admission patch removed both schedule annotations atomically; bodies=%v", bodies)
}

func TestScheduledRebootAtBeforeFutureForce(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	h.controllerPod("w1")
	at := h.cl.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	h.annotate("w1", nodestate.AnnSchedule, "now")
	h.annotate("w1", nodestate.AnnScheduleForce, at)
	h.leader()
	h.orch()

	if got := h.stateOf("w1"); got != nodestate.Draining {
		t.Fatalf("state = %q, want draining via reboot-at", got)
	}
	st := h.st("w1")
	if st.Request == nil || st.Request.By != "reboot-at" || st.Request.Force {
		t.Fatalf("request = %+v, want by=reboot-at force=false", st.Request)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "" {
		t.Fatalf("reboot-at = %q, want removed", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnScheduleForce); got != "" {
		t.Fatalf("reboot-at-force = %q, want removed with reboot-at", got)
	}
}

func TestScheduledRebootForceWinsWhenBothDue(t *testing.T) {
	h := newHarness(t, harnessOpts{windows: "[]"})
	h.node("w1")
	h.controllerPod("w1")
	h.annotate("w1", nodestate.AnnSchedule, "now")
	h.annotate("w1", nodestate.AnnScheduleForce, "now")
	h.leader()
	h.orch()

	if got := h.stateOf("w1"); got != nodestate.Draining {
		t.Fatalf("state = %q, want draining", got)
	}
	st := h.st("w1")
	if st.Request == nil || st.Request.By != "reboot-at-force" || !st.Request.Force {
		t.Fatalf("request = %+v, want by=reboot-at-force force=true", st.Request)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "" {
		t.Fatalf("reboot-at = %q, want removed", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnScheduleForce); got != "" {
		t.Fatalf("reboot-at-force = %q, want removed", got)
	}
}

func TestScheduledRebootForceHeldUntilDue(t *testing.T) {
	h := newHarness(t, harnessOpts{windows: "[]"})
	h.node("w1")
	h.controllerPod("w1")
	at := h.cl.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	h.annotate("w1", nodestate.AnnSchedule, "now")
	h.annotate("w1", nodestate.AnnScheduleForce, at)
	h.leader()
	h.orch()
	h.orch()

	if got := h.stateOf("w1"); got != "" {
		t.Fatalf("schedule admitted before force due: state = %q", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "now" {
		t.Fatalf("reboot-at = %q, want kept while held", got)
	}
	if h.eventCount("RebootAtHeld") != 1 {
		t.Fatalf("RebootAtHeld events = %d, want 1 (rate-limited)", h.eventCount("RebootAtHeld"))
	}

	h.cl.Advance(time.Hour)
	h.orch()
	if got := h.stateOf("w1"); got != nodestate.Draining {
		t.Fatalf("state = %q, want draining once force is due", got)
	}
	st := h.st("w1")
	if st.Request == nil || st.Request.By != "reboot-at-force" || !st.Request.Force {
		t.Fatalf("request = %+v, want by=reboot-at-force force=true", st.Request)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnSchedule); got != "" {
		t.Fatalf("reboot-at = %q, want removed with reboot-at-force", got)
	}
	if got := h.fake.NodeAnnotation("w1", nodestate.AnnScheduleForce); got != "" {
		t.Fatalf("reboot-at-force = %q, want removed", got)
	}
}
