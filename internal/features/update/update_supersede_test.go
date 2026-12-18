package update

// Goal provenance (PLAN.md §3.4, decision 35): a managed goal is
// superseded by the newest verified release; a pinned goal freezes
// automatic staging (quiescent anchor included) until the operator
// releases it; an unknown marker is not a pin and is stamped by the next
// controller write.

import (
	"strings"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

const (
	tsOld    = "202501010000"
	tsGoal   = "202601010000"
	tsNewest = "202608291203"
)

// threeReleaseIndex is kernelIndex with three own-flavor releases, so a
// node can run one, hold a second and need staging of a third.
func threeReleaseIndex() map[string][]byte {
	return map[string][]byte{
		"simplek8s." + tsOld + ".x86-64.img.zst":    []byte("k1"),
		"simplek8s." + tsGoal + ".x86-64.img.zst":   []byte("k2"),
		"simplek8s." + tsNewest + ".x86-64.img.zst": []byte("k3"),
	}
}

func (h *updateHarness) marker() string {
	return h.fake.NodeAnnotation("w1", nodestate.AnnGoalMarker)
}

func (h *updateHarness) logHas(want string) bool {
	return strings.Contains(h.logs(), want)
}

// TestManagedGoalSuperseded: running tsOld, a managed goal tsGoal staged
// but unbooted, tsNewest published — the occurrence stages tsNewest,
// re-points DEFAULT and moves both keys, protecting the superseded goal
// through the purge.
func TestManagedGoalSuperseded(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-"+tsOld+" (amd64)",
		map[string]string{
			nodestate.AnnNextKernel: tsGoal,
			nodestate.AnnGoalMarker: tsGoal,
		},
		[]string{tsOld, tsGoal})
	h.store.defGoal = tsGoal
	h.repo.set(t, threeReleaseIndex())
	h.markDeployed(tsGoal, "x86-64")
	h.tick()

	if got := h.store.stagedVersions(); len(got) != 1 || got[0] != tsNewest {
		t.Fatalf("staged = %v, want [%s]", got, tsNewest)
	}
	if got := h.store.staged[0].Protect; len(got) != 1 || got[0] != tsGoal {
		t.Fatalf("Protect = %v, want [%s] (the superseded goal)", got, tsGoal)
	}
	if got := h.nextKernel(); got != tsNewest {
		t.Fatalf("next-kernel = %q, want superseded %s", got, tsNewest)
	}
	if got := h.marker(); got != tsNewest {
		t.Fatalf("marker = %q, want %s", got, tsNewest)
	}
	if h.store.defGoal != tsNewest {
		t.Fatalf("DEFAULT = %q, want %s", h.store.defGoal, tsNewest)
	}
	if !h.logHas("update: pending goal superseded") || !h.logHas("from="+tsGoal) {
		t.Fatalf("missing supersede log:\n%s", h.logs())
	}
}

// TestPinnedHeldGoalDefers: the operator edited next-kernel (marker still
// names the previous goal) — nothing is staged and the Info deferral
// carries reason=pinned.
func TestPinnedHeldGoalDefers(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-"+tsOld+" (amd64)",
		map[string]string{
			nodestate.AnnNextKernel: tsGoal,
			nodestate.AnnGoalMarker: "202512120000",
		},
		[]string{tsOld, tsGoal})
	h.store.defGoal = tsGoal
	h.repo.set(t, threeReleaseIndex())
	h.tick()

	if got := h.store.stagedVersions(); len(got) != 0 {
		t.Fatalf("staged = %v, want none (pinned goal)", got)
	}
	if got := h.nextKernel(); got != tsGoal {
		t.Fatalf("next-kernel = %q, want the pin %s", got, tsGoal)
	}
	if got := h.marker(); got != "202512120000" {
		t.Fatalf("marker = %q, want the operator's (untouched)", got)
	}
	if h.store.defGoal != tsGoal {
		t.Fatalf("DEFAULT = %q, want the pinned goal %s", h.store.defGoal, tsGoal)
	}
	if !h.logHas("newest release deferred") || !h.logHas("reason=pinned") {
		t.Fatalf("missing pinned deferral log:\n%s", h.logs())
	}
	if h.logHas("pending goal superseded") {
		t.Fatalf("a pinned goal must never be superseded:\n%s", h.logs())
	}
}

// TestPinnedQuiescentAnchorFrozen: the pin also freezes the quiescent
// anchor — a node pinned to its running version receives no update.
func TestPinnedQuiescentAnchorFrozen(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-"+tsGoal+" (amd64)",
		map[string]string{
			nodestate.AnnNextKernel: tsGoal,
			nodestate.AnnGoalMarker: tsOld,
		},
		[]string{tsGoal})
	h.repo.set(t, threeReleaseIndex())
	h.tick()

	if got := h.store.stagedVersions(); len(got) != 0 {
		t.Fatalf("staged = %v, want none (quiescent pin)", got)
	}
	if got := h.nextKernel(); got != tsGoal {
		t.Fatalf("next-kernel = %q, want the pin", got)
	}
	if h.store.defGoal == tsNewest {
		t.Fatalf("DEFAULT re-pointed to %s over a pinned goal", tsNewest)
	}
	if !h.logHas("reason=pinned") {
		t.Fatalf("missing pinned deferral log:\n%s", h.logs())
	}
}

// TestPinnedQuiescentAdoptFrozenLogs: a pinned quiescent node whose
// newest release is *already staged* used to return from the adoption
// path without any log — the freeze was silent. It must be logged, and
// nothing may be adopted.
func TestPinnedQuiescentAdoptFrozenLogs(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-"+tsGoal+" (amd64)",
		map[string]string{
			nodestate.AnnNextKernel: tsGoal,
			nodestate.AnnGoalMarker: tsOld,
		},
		[]string{tsGoal, tsNewest})
	h.store.defGoal = tsGoal
	h.repo.set(t, threeReleaseIndex())
	h.tick()

	if got := h.nextKernel(); got != tsGoal {
		t.Fatalf("next-kernel = %q, want the pin (no adoption)", got)
	}
	if h.store.defGoal != tsGoal {
		t.Fatalf("DEFAULT = %q, want the pinned goal (no re-point)", h.store.defGoal)
	}
	if len(h.store.stagedVersions()) != 0 {
		t.Fatalf("staged = %v, want none", h.store.stagedVersions())
	}
	if !h.logHas("reason=pinned") {
		t.Fatalf("a frozen pin must be logged (adoption path):\n%s", h.logs())
	}
}

// TestFreshInstallDoesNotPin: a node with no update annotations (brand
// new controller install) bootstraps the goal and the marker in one
// patch, so the classification is managed — a fresh install can never
// create an unwanted pin.
func TestFreshInstallDoesNotPin(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-"+tsGoal+" (amd64)", nil, []string{tsGoal})
	h.repo.set(t, threeReleaseIndex())
	h.tick()

	if got := h.nextKernel(); got != tsNewest {
		t.Fatalf("next-kernel = %q, want %s", got, tsNewest)
	}
	if got := h.marker(); got != tsNewest {
		t.Fatalf("marker = %q, want %s (same patch as the goal)", got, tsNewest)
	}
	anns := map[string]string{
		nodestate.AnnNextKernel: h.nextKernel(),
		nodestate.AnnGoalMarker: h.marker(),
	}
	ui := nodestate.ParseUpdate(anns)
	if nodestate.GoalIsPinned(ui) || !nodestate.GoalIsManaged(ui) {
		t.Fatalf("fresh install classified as %+v, want managed", ui)
	}
}

// TestInheritedGoalIsUnknownNotPinned: a node that arrives with
// next-kernel already set and no marker (a pre-0.6 install, or an
// operator edit made before the upgrade) is *unknown*: not frozen
// (the quiescent anchor stamps the marker) and not supersedable while
// the goal is held — it keeps 0.5.x behaviour, never a silent pin.
func TestInheritedGoalIsUnknownNotPinned(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-"+tsOld+" (amd64)",
		map[string]string{nodestate.AnnNextKernel: tsGoal},
		[]string{tsOld, tsGoal})
	h.store.defGoal = tsGoal
	h.repo.set(t, threeReleaseIndex())
	h.markDeployed(tsGoal, "x86-64")
	h.tick()

	if got := h.nextKernel(); got != tsGoal {
		t.Fatalf("next-kernel = %q, want the inherited goal untouched", got)
	}
	if got := h.marker(); got != "" {
		t.Fatalf("marker = %q, want absent (unknown is not a pin)", got)
	}
	if len(h.store.stagedVersions()) != 0 {
		t.Fatalf("staged = %v, want none (deferred, like 0.5.x)", h.store.stagedVersions())
	}
	if !h.logHas(`reason="unknown marker"`) {
		t.Fatalf("missing unknown-marker deferral log:\n%s", h.logs())
	}
}

// TestUnknownMarkerIsNotAPin: a quiescent node whose marker is absent
// (pods that predate the annotation, operator-deleted goal) is *not*
// pinned — the anchor proceeds and stamps the marker.
func TestUnknownMarkerIsNotAPin(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-"+tsGoal+" (amd64)",
		map[string]string{nodestate.AnnNextKernel: tsGoal},
		[]string{tsGoal})
	h.repo.set(t, threeReleaseIndex())
	h.tick()

	if got := h.nextKernel(); got != tsNewest {
		t.Fatalf("next-kernel = %q, want anchored %s", got, tsNewest)
	}
	if got := h.marker(); got != tsNewest {
		t.Fatalf("marker = %q, want %s (stamped by the anchor)", got, tsNewest)
	}
}

// TestSupersedeHonorsRebootState: requested (queued, not admitted) lets
// the goal move; in-flight and resting states do not.
func TestSupersedeHonorsRebootState(t *testing.T) {
	cases := []struct {
		state      string
		superseded bool
		reason     string
	}{
		{nodestate.StateValue(nodestate.Requested, time.Now()), true, ""},
		{nodestate.StateValue(nodestate.Draining, time.Now()), false, "reason=\"reboot in flight\""},
		{nodestate.StateValue(nodestate.Rebooting, time.Now()), false, "reason=\"reboot in flight\""},
		{nodestate.StateValue(nodestate.Completed, time.Now()), false, "reason=\"resting state\""},
		{nodestate.StateValue(nodestate.Failed, time.Now()), false, "reason=\"resting state\""},
	}
	for _, tc := range cases {
		t.Run(tc.state, func(t *testing.T) {
			h := newUpdateHarness(t, "6.18.48-simplek8s-"+tsOld+" (amd64)",
				map[string]string{
					nodestate.AnnNextKernel: tsGoal,
					nodestate.AnnGoalMarker: tsGoal,
					nodestate.AnnState:      tc.state,
				},
				[]string{tsOld, tsGoal})
			h.store.defGoal = tsGoal
			h.repo.set(t, threeReleaseIndex())
			h.markDeployed(tsGoal, "x86-64")
			h.tick()

			got := h.nextKernel()
			if tc.superseded {
				if got != tsNewest {
					t.Fatalf("next-kernel = %q, want superseded %s", got, tsNewest)
				}
				return
			}
			if got != tsGoal {
				t.Fatalf("next-kernel = %q, want the held goal %s", got, tsGoal)
			}
			if len(h.store.stagedVersions()) != 0 {
				t.Fatalf("staged = %v, want none", h.store.stagedVersions())
			}
			if !h.logHas(tc.reason) {
				t.Fatalf("missing %s in logs:\n%s", tc.reason, h.logs())
			}
		})
	}
}

// TestSupersedeDeferralIsRateLimited: the Info deferral fires once per
// (latest, goal, reason); later occurrences log at Debug only.
func TestSupersedeDeferralIsRateLimited(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-"+tsOld+" (amd64)",
		map[string]string{
			nodestate.AnnNextKernel: tsGoal,
			nodestate.AnnGoalMarker: "202512120000",
		},
		[]string{tsOld, tsGoal})
	h.store.defGoal = tsGoal
	h.repo.set(t, threeReleaseIndex())
	h.tick()
	h.tick() // same occurrence? claim blocks a re-check; second cycle logs nothing new
	if n := strings.Count(h.logs(), "level=INFO msg=\"update: newest release deferred\""); n != 1 {
		t.Fatalf("deferral Info count = %d, want 1:\n%s", n, h.logs())
	}
}
