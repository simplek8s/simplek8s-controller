package reboot

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

func viewOf(t *testing.T, h *harness, name string) *view {
	t.Helper()
	nodes, err := h.f.kube.ListNodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range buildViews(nodes) {
		if v.node.Metadata.Name == name {
			return v
		}
	}
	t.Fatalf("node %s not found", name)
	return nil
}

func kubePod(ns, name, node, phase string, labels map[string]string, terminating bool, owners ...kube.OwnerReference) kube.Pod {
	var p kube.Pod
	p.Metadata.Namespace = ns
	p.Metadata.Name = name
	p.Metadata.Labels = labels
	p.Metadata.OwnerReferences = owners
	p.Spec.NodeName = node
	p.Status.Phase = phase
	if terminating {
		ts := kube.Time(time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC))
		p.Metadata.DeletionTimestamp = &ts
	}
	return p
}

func TestDrainHelpers(t *testing.T) {
	cases := []struct {
		ds   *denyState
		want time.Duration
	}{
		{nil, 0},
		{&denyState{count: 0}, 0},
		{&denyState{count: 1}, 5 * time.Second},
		{&denyState{count: 2}, 10 * time.Second},
		{&denyState{count: 4}, 40 * time.Second},
		{&denyState{count: 5}, 60 * time.Second},
		{&denyState{count: 10}, 60 * time.Second},
	}
	for _, c := range cases {
		if got := denyBackoff(c.ds); got != c.want {
			t.Errorf("denyBackoff(%+v) = %v, want %v", c.ds, got, c.want)
		}
	}

	forceCases := []struct {
		name string
		st   *nodestate.NodeState
		want bool
	}{
		{"nil request", &nodestate.NodeState{}, false},
		{"absent request", &nodestate.NodeState{Request: &nodestate.RequestInfo{}}, false},
		{"corrupt request", &nodestate.NodeState{Request: &nodestate.RequestInfo{Present: true, ParseError: "bad"}}, false},
		{"not forced", &nodestate.NodeState{Request: &nodestate.RequestInfo{Present: true}}, false},
		{"forced", &nodestate.NodeState{Request: &nodestate.RequestInfo{Present: true, Force: true}}, true},
	}
	for _, c := range forceCases {
		if got := forceOf(c.st); got != c.want {
			t.Errorf("%s: forceOf = %v, want %v", c.name, got, c.want)
		}
	}

	var noOwner kube.Pod
	if got := ownerKey(&noOwner); got != "none" {
		t.Errorf("ownerKey(no owners) = %q, want none", got)
	}
	noOwner.Metadata.OwnerReferences = []kube.OwnerReference{{Kind: "ReplicaSet", Name: "rs"}}
	if got := ownerKey(&noOwner); got != "ReplicaSet/rs" {
		t.Errorf("ownerKey = %q, want ReplicaSet/rs", got)
	}

	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	managedCreated := kube.Time(now.Add(time.Hour))
	noOwner.Metadata.CreationTimestamp = &managedCreated
	if nodeBoundAfter(&noOwner, time.Time{}) {
		t.Error("zero since: want false")
	}
	if !nodeBoundAfter(&noOwner, now) {
		t.Error("managed pod created after since: want true")
	}
	var unmanagedPod kube.Pod
	created := kube.Time(now.Add(time.Hour))
	unmanagedPod.Metadata.CreationTimestamp = &created
	if nodeBoundAfter(&unmanagedPod, now) {
		t.Error("unmanaged pod: want false")
	}
}

func TestEvictAndForceDeleteTerminatingPods(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	now := h.cl.Now()
	del := kube.Time(now)
	var p kube.Pod
	p.Metadata.Namespace = "default"
	p.Metadata.Name = "terminating"
	p.Metadata.DeletionTimestamp = &del

	h.f.evictPods(context.Background(), []kube.Pod{p}, now, false)
	if _, failed := h.f.forceDeletePods(context.Background(), []kube.Pod{p}); failed {
		t.Fatal("forceDeletePods on terminating pod should not fail")
	}
}

func TestStartCommandAndDefaults(t *testing.T) {
	if err := startCommand(context.Background(), []string{"/bin/true"}); err != nil {
		t.Fatalf("startCommand(/bin/true) = %v", err)
	}
	if err := startCommand(context.Background(), []string{"/nonexistent/simplek8s-no-such-binary"}); err == nil {
		t.Fatal("startCommand(missing binary) = nil, want error")
	}
	if err := defaultStartReboot([]string{"/bin/true"})(context.Background()); err != nil {
		t.Fatalf("defaultStartReboot(/bin/true) = %v", err)
	}
	if id, err := defaultBootID(); err == nil && id == "" {
		t.Error("defaultBootID returned empty boot id without error")
	}
}

func TestNewDefaults(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	f := New(h.eng, Config{NodeName: "w1", PodUID: "uid-x"})
	if f.cfg.Features == nil || f.cfg.Now == nil || f.log == nil || f.cfg.BootIDFunc == nil ||
		f.cfg.StartReboot == nil || len(f.cfg.RebootCmd) == 0 {
		t.Fatalf("New defaults incomplete: %+v", f.cfg)
	}
	if got := f.cfg.Features(); got.MaxConcurrentReboots != 1 {
		t.Errorf("default features MaxConcurrentReboots = %d, want 1", got.MaxConcurrentReboots)
	}
	if f.cfg.Now().IsZero() {
		t.Error("default Now returned zero time")
	}
}

func TestLocalPreconditionsAndCorruptExec(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	h.local()
	h.request("w1", false)
	h.local()
	if h.reboots != 0 {
		t.Fatalf("local without rebooting state issued %d reboots", h.reboots)
	}
	h.fake.RemoveNode("w1")
	h.local()

	h2 := newHarness(t, harnessOpts{})
	h2.node("w1")
	h2.fake.SetNode("w1", map[string]string{
		nodestate.AnnState: nodestate.StateValue(nodestate.Rebooting, h2.cl.Now()),
		nodestate.AnnExec:  `{"issuedAt":`,
	}, false, nil, "uid-w1")
	h2.local()
	if n := h2.eventCount("CorruptRebootExec"); n != 1 {
		t.Fatalf("CorruptRebootExec events = %d, want 1", n)
	}
}

func TestLocalBootIDError(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.driveToRebooting("w1", false)
	h.bootErr = errors.New("no boot id")
	h.local()
	if h.reboots != 0 {
		t.Fatalf("local with boot-id error issued %d reboots", h.reboots)
	}
	if s := h.st("w1"); s.Exec != nil && s.Exec.Present {
		t.Fatalf("exec should stay absent when boot id fails: %+v", s.Exec)
	}
}

func TestLocalIssueGuardAbortAndGuardedPatch(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.driveToRebooting("w1", false)
	node, err := h.f.kube.GetNode(context.Background(), "w1")
	if err != nil {
		t.Fatal(err)
	}
	h.f.localIssue(context.Background(), node, "boot-x", h.cl.Now(), 1, func(*nodestate.NodeState) bool {
		return false
	})
	if h.reboots != 0 {
		t.Fatalf("guarded localIssue issued %d reboots", h.reboots)
	}
	if s := h.st("w1"); s.Exec != nil && s.Exec.Present {
		t.Fatalf("guard false must not patch exec: %+v", s.Exec)
	}

	h2 := newHarness(t, harnessOpts{})
	h2.node("w1")
	if applied, err := h2.f.guardedExecPatch(context.Background(), "1", func(*nodestate.NodeState) bool {
		return true
	}, nodestate.ExecInfo{}); applied || err != nil {
		t.Fatalf("guardedExecPatch on non-rebooting node = (%v,%v), want (false,nil)", applied, err)
	}

	h3 := newHarness(t, harnessOpts{})
	h3.node("w1")
	h3.fake.InjectFailure("/api/v1/nodes/w1", 10)
	if _, err := h3.f.guardedExecPatch(context.Background(), "1", func(*nodestate.NodeState) bool {
		return true
	}, nodestate.ExecInfo{}); err == nil {
		t.Fatal("guardedExecPatch with API failure = nil, want error")
	}
}

func TestLocalConfirmEarlyReturnAndPatchError(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.driveToRebooting("w1", false)
	h.issue("w1")
	h.bootID = "boot-2"
	h.cl.Advance(time.Second)
	h.local()
	if s := h.st("w1").Exec; s == nil || s.ConfirmedAt == nil {
		t.Fatal("confirmedAt not set")
	}
	h.local() // ConfirmedAt already set: early return
	if s := h.st("w1").Exec; s == nil || s.ConfirmedAt == nil {
		t.Fatal("confirmedAt lost after repeat local")
	}

	h2 := newHarness(t, harnessOpts{})
	h2.driveToRebooting("w1", false)
	h2.issue("w1")
	node, err := h2.f.kube.GetNode(context.Background(), "w1")
	if err != nil {
		t.Fatal(err)
	}
	execInfo := h2.st("w1").Exec
	h2.fake.InjectFailure("/api/v1/nodes/w1", 10)
	h2.f.localConfirm(context.Background(), node, execInfo, h2.cl.Now())
	if s := h2.st("w1").Exec; s == nil || s.ConfirmedAt != nil {
		t.Fatalf("confirm patch error should leave confirmedAt nil: %+v", s)
	}
}

func TestLocalFailedAbortAndError(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	h.f.localFailed(context.Background(), "boom")
	if n := h.eventCount("RebootFailed"); n != 0 {
		t.Fatalf("localFailed on non-rebooting node emitted %d events", n)
	}

	h2 := newHarness(t, harnessOpts{})
	h2.driveToRebooting("w1", false)
	h2.fake.InjectFailure("/api/v1/nodes/w1", 10)
	h2.f.localFailed(context.Background(), "boom")
	if n := h2.eventCount("RebootFailed"); n != 0 {
		t.Fatalf("localFailed with API error emitted %d events", n)
	}
}

func TestLoadCycleInputsErrors(t *testing.T) {
	for _, suffix := range []string{"/api/v1/nodes", "/api/v1/pods", "/apis/policy/v1/poddisruptionbudgets"} {
		t.Run(suffix, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			h.fake.InjectFailure(suffix, 20)
			if _, _, _, ok := h.f.loadCycleInputs(context.Background()); ok {
				t.Fatalf("loadCycleInputs with %s failure = ok", suffix)
			}
			h.fake.InjectFailure(suffix, 20)
			h.orch() // runOrchestrator must return when inputs fail
		})
	}
}

func TestRunAdmissionListNodesError(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.fake.InjectFailure("/api/v1/nodes", 10)
	h.f.runAdmission(context.Background(), nil, nil, h.cl.Now(), h.f.cfg.Features())
}

func TestAdmitOneBranches(t *testing.T) {
	// Lease ownership lost before the patch.
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	h.request("w1", false)
	h.leader()
	h.fake.InjectFailure("/leases/simplek8s-controller-leader", 20)
	h.orch()
	if got := h.stateOf("w1"); got != nodestate.Requested {
		t.Fatalf("lease lost: state = %q, want requested", got)
	}
	if n := h.eventCount("RebootDraining"); n != 0 {
		t.Fatalf("lease lost emitted %d RebootDraining events", n)
	}

	// State raced out of requested before the admission patch.
	h2 := newHarness(t, harnessOpts{})
	h2.node("w1")
	h2.leader()
	h2.fake.SetNode("w1", map[string]string{
		nodestate.AnnState: nodestate.StateValue(nodestate.Draining, h2.cl.Now()),
	}, false, nil, "uid-w1")
	v := viewOf(t, h2, "w1")
	if stop := h2.f.admitOne(context.Background(), v, h2.cl.Now()); stop {
		t.Fatal("admitOne on non-requested state should return false (continue queue)")
	}

	// PatchTransition fails with a non-conflict error.
	h3 := newHarness(t, harnessOpts{})
	h3.node("w1")
	h3.request("w1", false)
	h3.leader()
	v3 := viewOf(t, h3, "w1")
	h3.fake.InjectFailure("/api/v1/nodes/w1", 10)
	if stop := h3.f.admitOne(context.Background(), v3, h3.cl.Now()); !stop {
		t.Fatal("admitOne on patch error should stop the admission loop")
	}
}

func TestManageRebootingNoEvidence(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.driveToRebooting("w1", false)
	h.issue("w1")
	h.orch()
	if got := h.stateOf("w1"); got != nodestate.Rebooting {
		t.Fatalf("state = %q, want rebooting (no completion evidence)", got)
	}
}

func TestTransitionAbortAndError(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	v := viewOf(t, h, "w1")
	h.f.transition(context.Background(), v, nodestate.Draining, func(*kube.Node) map[string]any {
		return map[string]any{"metadata": map[string]any{}}
	}, "ShouldNotFire", "msg", false)
	if n := h.eventCount("ShouldNotFire"); n != 0 {
		t.Fatalf("aborted transition emitted %d events", n)
	}

	h2 := newHarness(t, harnessOpts{})
	h2.node("w1")
	v2 := viewOf(t, h2, "w1")
	h2.fake.InjectFailure("/api/v1/nodes/w1", 10)
	h2.f.transition(context.Background(), v2, nodestate.Draining, func(*kube.Node) map[string]any {
		return map[string]any{"metadata": map[string]any{}}
	}, "ShouldNotFireErr", "msg", false)
	if n := h2.eventCount("ShouldNotFireErr"); n != 0 {
		t.Fatalf("failed transition emitted %d events", n)
	}
}

func TestUncordonRuleCorruptStatus(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.labels["w1"] = nil
	h.fake.SetNode("w1", map[string]string{
		nodestate.AnnState:  nodestate.StateValue(nodestate.Failed, h.cl.Now()),
		nodestate.AnnStatus: `{"cordonedPrev":`,
	}, true, nil, "uid-w1")
	h.leader()
	h.orch()
	if !h.unsched("w1") {
		t.Fatal("corrupt cordonedPrev must preserve the cordon")
	}
	if n := h.eventCount("UncordonBlocked"); n != 1 {
		t.Fatalf("UncordonBlocked events = %d, want 1", n)
	}
}

func TestUncordonEarlyReturns(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	var missing kube.Node
	missing.Metadata.Name = "missing"
	h.f.uncordon(context.Background(), &view{node: &missing})

	h.node("w1")
	h.f.uncordon(context.Background(), viewOf(t, h, "w1"))
}

func TestWriteBlockedByBranches(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.node("w1")
	h.f.writeBlockedBy(context.Background(), viewOf(t, h, "w1"), []string{"a/b"})

	h2 := newHarness(t, harnessOpts{})
	h2.node("w1")
	h2.request("w1", false)
	v := viewOf(t, h2, "w1")
	h2.fake.InjectFailure("/api/v1/nodes/w1", 10)
	h2.f.writeBlockedBy(context.Background(), v, []string{"a/b"})
	if got := h2.stateOf("w1"); got != nodestate.Requested {
		t.Fatalf("state = %q, want requested after failed blockedBy update", got)
	}
}

func TestJoinAndSortQueue(t *testing.T) {
	if got := join([]string{"a", "b", "c"}); got != "a, b, c" {
		t.Errorf("join = %q", got)
	}
	if got := join(nil); got != "" {
		t.Errorf("join(nil) = %q, want empty", got)
	}

	since := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	mk := func(name string, cp bool, at time.Time) *view {
		n := &kube.Node{}
		n.Metadata.Name = name
		if cp {
			n.Metadata.Labels = map[string]string{"node-role.kubernetes.io/control-plane": ""}
		}
		st := nodestate.Parse(map[string]string{
			nodestate.AnnState: nodestate.StateValue(nodestate.Requested, at),
		})
		return &view{node: n, st: st, ready: true, cp: cp}
	}
	queue := []*view{
		mk("cp1", true, since),
		mk("w1", false, since),
		mk("a", false, since),
	}
	sortQueue(queue)
	if queue[0].node.Metadata.Name != "a" || queue[1].node.Metadata.Name != "w1" || queue[2].node.Metadata.Name != "cp1" {
		t.Fatalf("sort order = %s, %s, %s; want a, w1, cp1",
			queue[0].node.Metadata.Name, queue[1].node.Metadata.Name, queue[2].node.Metadata.Name)
	}
}

func TestPDBBlockedBranches(t *testing.T) {
	node := &kube.Node{}
	node.Metadata.Name = "w1"

	nilSel := &kube.PodDisruptionBudget{}
	nilSel.Metadata.Namespace = "default"
	nilSel.Metadata.Name = "nilsel"

	web := &kube.PodDisruptionBudget{}
	web.Metadata.Namespace = "default"
	web.Metadata.Name = "web"
	web.Spec.Selector = &kube.LabelSelector{MatchLabels: map[string]string{"app": "web"}}
	web.Status.DisruptionsAllowed = 0

	rs := kube.OwnerReference{Kind: "ReplicaSet", Name: "rs"}
	sel := map[string]string{"app": "web"}
	pods := []kube.Pod{
		kubePod("other", "ns-mismatch", "w1", "Running", sel, false, rs),
		kubePod("default", "label-mismatch", "w1", "Running", map[string]string{"app": "db"}, false, rs),
		kubePod("default", "pending", "w1", "Pending", sel, false, rs),
		kubePod("default", "terminating", "w1", "Running", sel, true, rs),
		kubePod("default", "other-node", "w2", "Running", sel, false, rs),
		kubePod("default", "good", "w1", "Running", sel, false, rs),
	}
	got := pdbBlocked(node, []kube.PodDisruptionBudget{*nilSel, *web}, pods)
	if len(got) != 1 || got[0] != "default/web" {
		t.Fatalf("pdbBlocked = %v, want [default/web]", got)
	}

	web.Status.DisruptionsAllowed = 1
	if got := pdbBlocked(node, []kube.PodDisruptionBudget{*web}, pods); len(got) != 0 {
		t.Fatalf("pdbBlocked with allowed=1 = %v, want none", got)
	}
}

func TestIsMirrorOfStaticAnnotationWithoutNodeOwner(t *testing.T) {
	var p kube.Pod
	p.Metadata.Annotations = map[string]string{"kubernetes.io/config.mirror": "x"}
	p.Metadata.OwnerReferences = []kube.OwnerReference{{Kind: "ReplicaSet", Name: "rs"}}
	if isMirrorOfStatic(&p) {
		t.Fatal("mirror annotation without Node owner must not be static")
	}
}
