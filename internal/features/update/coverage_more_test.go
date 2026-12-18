package update

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/config"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
	updatecore "github.com/simplek8s/simplek8s-controller/internal/updatecore"
)

func openRebootsConfig() config.Config {
	fc, _ := config.Parse(config.Defaults(), map[string]string{
		"reboots.windows": `["@every 2m"]`,
	})
	return fc
}

func TestReconcileBootloaderBranches(t *testing.T) {
	ctx := context.Background()
	if (&Feature{cfg: Config{}}).reconcileBootloader(ctx, mkNode("w1", "", nil), false) {
		t.Fatal("nil store must not reconcile")
	}

	h := newUpdateHarness(t, "6.18.48-simplek8s-202601010000 (amd64)", nil, nil)
	if h.f.reconcileBootloader(ctx, mkNode("missing", "", nil), false) {
		t.Fatal("missing fresh node must not reconcile")
	}
	if h.f.reconcileBootloader(ctx, mkNode("w1", "", nil), false) {
		t.Fatal("absent goal must not reconcile")
	}

	// Malformed goal with unresolved flavor: skip correction.
	h.fake.SetNode("w2", map[string]string{nodestate.AnnNextKernel: "banana"}, false, nil, "uid-w2")
	if h.f.reconcileBootloader(ctx, mkNode("w2", "", nil), false) {
		t.Fatal("malformed goal without arch must not write")
	}

	// Well-formed goal with unresolved flavor: skip reconcile.
	h.fake.SetNode("w3", map[string]string{nodestate.AnnNextKernel: "202601010000"}, false, nil, "uid-w3")
	if h.f.reconcileBootloader(ctx, mkNode("w3", "", nil), false) {
		t.Fatal("goal without arch must not write")
	}
}

func TestEnsureBootGoalAndSafeStateHelpers(t *testing.T) {
	ctx := context.Background()
	h := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, nil)

	// ErrGoalAbsent records the known goal and reports not ok.
	if rep, ok := h.f.ensureBootGoal(ctx, "209901010000", "x86-64"); rep || ok {
		t.Fatalf("ErrGoalAbsent = (%v,%v)", rep, ok)
	}
	// Generic error warns and reports not ok.
	cs := wrapStore(h)
	cs.ensureErr = errors.New("ensure boom")
	if rep, ok := h.f.ensureBootGoal(ctx, "209901010000", "x86-64"); rep || ok {
		t.Fatalf("generic error = (%v,%v)", rep, ok)
	}
	cs.ensureErr = nil

	// rearmIfCompleted on a missing node warns without crashing.
	if h.f.rearmIfCompleted(ctx, "missing") {
		t.Fatal("missing node must not rearm")
	}

	// safeState scan error.
	cs.kernelsErr = errors.New("kernels failed")
	if _, _, err := h.f.safeState(ctx, "", "x86-64"); err == nil {
		t.Fatal("want safeState scan error")
	}
	cs.kernelsErr = nil

	// safeState skips foreign flavors and picks newest own flavor.
	h.store.mu.Lock()
	h.store.vers = []string{"202501010000", "202602020000"}
	h.store.flavors = map[string]string{"202501010000": "rpi4", "202602020000": "x86-64"}
	h.store.mu.Unlock()
	if target, del, err := h.f.safeState(ctx, "", "x86-64"); err != nil || del || target != "202602020000" {
		t.Fatalf("safeState newest = %q, %v, %v", target, del, err)
	}

	// safeState with no own-flavor kernel deletes the annotation.
	h.store.mu.Lock()
	h.store.vers = []string{"202501010000"}
	h.store.flavors = map[string]string{"202501010000": "rpi4"}
	h.store.mu.Unlock()
	if target, del, err := h.f.safeState(ctx, "", "x86-64"); err != nil || !del || target != "" {
		t.Fatalf("safeState delete = %q, %v, %v", target, del, err)
	}
}

func TestApplySafeStateBranches(t *testing.T) {
	ctx := context.Background()

	// safeState error branch.
	h := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, []string{"202601010000"})
	cs := wrapStore(h)
	cs.kernelsErr = errors.New("scan failed")
	if h.f.applySafeState(ctx, "w1", "bad", "", "x86-64") {
		t.Fatal("scan failure must not correct")
	}
	cs.kernelsErr = nil

	// PatchTransition error (missing node) branch.
	if h.f.applySafeState(ctx, "missing", "bad", "", "x86-64") {
		t.Fatal("missing node must not correct")
	}

	// Deletion path: empty partition -> annotation deleted.
	h2 := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{nodestate.AnnNextKernel: "202601010000"}, nil)
	if !h2.f.applySafeState(ctx, "w1", "202601010000", "", "x86-64") {
		t.Fatal("deletion correction must land")
	}
	if got := h2.fake.NodeAnnotation("w1", nodestate.AnnNextKernel); got != "" {
		t.Fatalf("annotation not deleted: %q", got)
	}

	// Correction with re-point failure: annotation corrected, warning logged.
	h3 := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{nodestate.AnnNextKernel: "bad"}, []string{"202601010000"})
	cs3 := wrapStore(h3)
	cs3.ensureErr = errors.New("repoint failed")
	if !h3.f.applySafeState(ctx, "w1", "bad", "", "x86-64") {
		t.Fatal("correction must land even when re-point fails")
	}
	if got := h3.fake.NodeAnnotation("w1", nodestate.AnnNextKernel); got != "202601010000" {
		t.Fatalf("annotation = %q, want corrected", got)
	}
}

func TestMaybeEnqueueBranches(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	fc := openRebootsConfig()
	eligible := mkNode("w1", "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{nodestate.AnnNextKernel: "202601010000"})

	// Unresolved flavor.
	h := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, nil)
	h.f.maybeEnqueue(ctx, eligible, fc, now)
	if len(h.store.stagedVersions()) != 0 {
		t.Fatal("unresolved flavor must not enqueue")
	}

	// Cached flavor but nil store.
	h2 := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, nil)
	h2.f.mu.Lock()
	h2.f.flavor = "x86-64"
	h2.f.flavorKnown = true
	h2.f.mu.Unlock()
	h2.f.cfg.Store = nil
	h2.f.maybeEnqueue(ctx, eligible, fc, now)

	// EnsureBootGoal generic error.
	h3 := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, []string{"202601010000"})
	cs := wrapStore(h3)
	cs.ensureErr = errors.New("ensure failed")
	h3.f.maybeEnqueue(ctx, eligible, fc, now)

	// EnsureBootGoal ErrGoalAbsent.
	h4 := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, []string{"202501010000"})
	h4.f.maybeEnqueue(ctx, eligible, fc, now)
	if got := stateOf(h4); got != "" {
		t.Fatalf("state = %q, want absent", got)
	}

	// Enqueue patch failure (injected API failure after EnsureBootGoal).
	h5 := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{nodestate.AnnNextKernel: "202601010000"}, []string{"202601010000", "202501010000"})
	h5.fake.InjectFailure("/w1", 10)
	h5.f.maybeEnqueue(ctx, eligible, fc, now)
	if got := stateOf(h5); got != "" {
		t.Fatalf("state = %q, want absent after patch failure", got)
	}
}

func TestBootstrapAndClaimCheckBranches(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	h := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, []string{"202601010000"})

	// Nil store.
	h.f.cfg.Store = nil
	if h.f.bootstrap(ctx, mkNode("w1", "6.18.48-simplek8s-202501010000 (amd64)", nil)) {
		t.Fatal("nil store must not bootstrap")
	}

	// Versions scan error.
	h2 := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, []string{"202601010000"})
	cs := wrapStore(h2)
	cs.versionsErr = errors.New("versions failed")
	if h2.f.bootstrap(ctx, mkNode("w1", "6.18.48-simplek8s-202501010000 (amd64)", nil)) {
		t.Fatal("versions error must not bootstrap")
	}

	// Patch failure (missing node) and abort (fresh already anchored).
	if h2.f.bootstrap(ctx, mkNode("missing", "6.18.48-simplek8s-202501010000 (amd64)", nil)) {
		t.Fatal("missing node must not bootstrap")
	}
	h2.fake.SetNode("w2", map[string]string{nodestate.AnnNextKernel: "202601010000"}, false, nil, "uid-w2")
	if h2.f.bootstrap(ctx, mkNode("w2", "6.18.48-simplek8s-202501010000 (amd64)", nil)) {
		t.Fatal("fresh already anchored must abort bootstrap")
	}

	// claimCheck non-abort error.
	node := mkNode("w1", "", nil)
	h2.fake.InjectFailure("/w1", 10)
	if h2.f.claimCheck(ctx, node, now) {
		t.Fatal("claim failure must return false")
	}
	// claimCheck abort: fresh node already claims a newer occurrence.
	h3 := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{nodestate.AnnUpdateLastCheck: "2026-09-05T12:02:00Z"}, nil)
	if h3.f.claimCheck(ctx, mkNode("w1", "", nil), now) {
		t.Fatal("aborted claim must return false")
	}
}

func TestMaybeStageAndScanBootStateErrors(t *testing.T) {
	ctx := context.Background()
	h := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, []string{"202601010000"})
	fc := h.f.cfg.Features()
	node := mkNode("w1", "6.18.48-simplek8s-202501010000 (amd64)", nil)

	// Nil store and empty arch short-circuit.
	h.f.cfg.Store = nil
	if h.f.maybeStage(ctx, node, fc, CheckResult{Arch: "x86-64"}) {
		t.Fatal("nil store must not stage")
	}
	h.f.cfg.Store = h.store
	if h.f.maybeStage(ctx, node, fc, CheckResult{}) {
		t.Fatal("empty arch must not stage")
	}

	// Kernels error and Deployed error paths in scanBootState.
	cs := wrapStore(h)
	cs.kernelsErr = errors.New("kernels failed")
	if _, _, ok := h.f.scanBootState(ctx, "x86-64"); ok {
		t.Fatal("kernels error must fail scan")
	}
	cs.kernelsErr = nil
	cs.deployedErr = errors.New("deployed failed")
	if _, _, ok := h.f.scanBootState(ctx, "x86-64"); ok {
		t.Fatal("deployed error must fail scan")
	}
	cs.deployedErr = nil
	if h.f.maybeStage(ctx, node, fc, CheckResult{Arch: "x86-64"}) {
		t.Fatal("empty sums with no goal must not stage")
	}
}

func TestStageAnchoredGoalDirtyAndAdoptBranches(t *testing.T) {
	ctx := context.Background()
	const goal = "202601010000"
	const next = "202608291203"

	// stageAnchoredGoal: staging completes a pre-pinned version with a
	// completed M1 state, so rearm succeeds and dirty is true.
	h := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{
			nodestate.AnnNextKernel: goal,
			nodestate.AnnState:      nodestate.StateValue(nodestate.Completed, time.Now()),
		},
		[]string{"202501010000", goal})
	res := CheckResult{
		Arch: "x86-64", URL: h.repo.URL(),
		Latest: next,
		Sums:   h.repo.filesChecksums(),
	}
	node := mkNode("w1", "6.18.48-simplek8s-202501010000 (amd64)", map[string]string{
		nodestate.AnnNextKernel: goal,
		nodestate.AnnState:      nodestate.StateValue(nodestate.Completed, time.Now()),
	})
	ui := nodestate.ParseUpdate(node.Metadata.Annotations)
	localSet := map[string]bool{"202501010000": true, goal: true}
	dirty, corrected := h.f.stageAnchoredGoal(ctx, node, h.f.cfg.Features(), res, ui,
		"202501010000", "x86-64", localSet, func(string) bool { return false })
	if corrected || !dirty {
		t.Fatalf("stageAnchoredGoal = dirty %v corrected %v", dirty, corrected)
	}

	// adoptStagedLatest: EnsureBootGoal failure logs but still reports done.
	ha := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{nodestate.AnnNextKernel: "202501010000"}, nil)
	resA := CheckResult{Available: true, Latest: next, Arch: "x86-64"}
	nodeA := mkNode("w1", "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{nodestate.AnnNextKernel: "202501010000"})
	uiA := nodestate.ParseUpdate(nodeA.Metadata.Annotations)
	csA := wrapStore(ha)
	csA.ensureErr = errors.New("adopt repoint failed")
	dirty, done := ha.f.adoptStagedLatest(ctx, nodeA, resA, uiA, "202501010000", "x86-64", func(string) bool { return true })
	if !dirty || !done {
		t.Fatalf("adopt with ensure error = dirty %v done %v", dirty, done)
	}

	// adoptStagedLatest: anchor fails, not pinned -> done true.
	hb := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{nodestate.AnnNextKernel: "202501010000"}, nil)
	hb.fake.InjectFailure("/w1", 10)
	dirty, done = hb.f.adoptStagedLatest(ctx, nodeA, resA, uiA, "202501010000", "x86-64", func(string) bool { return true })
	if dirty || !done {
		t.Fatalf("adopt anchor failure = dirty %v done %v", dirty, done)
	}

	// adoptStagedLatest: anchor fails on a pinned quiescent node -> done false.
	hc := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{
			nodestate.AnnNextKernel: "202501010000",
			nodestate.AnnGoalMarker: "202401010000",
		}, nil)
	nodeC := mkNode("w1", "6.18.48-simplek8s-202501010000 (amd64)", map[string]string{
		nodestate.AnnNextKernel: "202501010000",
		nodestate.AnnGoalMarker: "202401010000",
	})
	uiC := nodestate.ParseUpdate(nodeC.Metadata.Annotations)
	dirty, done = hc.f.adoptStagedLatest(ctx, nodeC, resA, uiC, "202501010000", "x86-64", func(string) bool { return true })
	if dirty || done {
		t.Fatalf("pinned adopt failure = dirty %v done %v", dirty, done)
	}
}

func TestAnchorEventAndVerifyExtraBranches(t *testing.T) {
	ctx := context.Background()
	h := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, nil)

	// anchor error path on missing node.
	if h.f.anchor(ctx, mkNode("missing", "", nil), "202601010000", "202501010000") {
		t.Fatal("anchor on missing node must fail")
	}

	// event creation failure is swallowed (debug log).
	h.fake.InjectFailure("events", 1)
	h.f.event("w1", "TestEvent", "message", false)

	// Run list failure.
	hp := newPlanHarness(t)
	hp.fake.InjectFailure("/nodes", 1)
	hp.f.Run(ctx)

	// verifyNodes drops memory for removed nodes.
	hv := newPlanHarness(t)
	hv.node("w9", "6.18.48-simplek8s-202501010000 (amd64)", map[string]string{
		nodestate.AnnNextKernel: "202601010000",
	})
	hv.leader()
	hv.orch()
	if _, ok := hv.f.nonQuiescent["w9"]; !ok {
		t.Fatal("non-quiescent node not recorded")
	}
	hv.fake.RemoveNode("w9")
	hv.orch()
	if _, ok := hv.f.nonQuiescent["w9"]; ok {
		t.Fatal("removed node should be dropped from nonQuiescent")
	}
}

func TestMigrateCleanupErrorBranches(t *testing.T) {
	ctx := context.Background()
	h := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, nil)
	h.f.cfg.NodeName = "missing"
	h.f.cleanLeftoverEligible(ctx)

	h2 := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, nil)
	h2.fake.InjectFailure("/w1", 10)
	h2.f.cleanLeftoverEligible(ctx)

	// Discovered marker aborts (already absent).
	h3 := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)", nil, nil)
	h3.f.cleanLeftoverEligible(ctx)
	_ = updatecore.ErrGoalAbsent
}
