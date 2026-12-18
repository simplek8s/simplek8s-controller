package nodestate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kube"
)

func TestInFlightNilAndInactive(t *testing.T) {
	var ns NodeState
	if ns.InFlight() {
		t.Fatal("nil state must not be in flight")
	}
	ns = *Parse(map[string]string{AnnState: StateValue(Requested, time.Now())})
	if ns.InFlight() {
		t.Fatal("requested state must not hold an in-flight slot")
	}
}

func TestParseStateTolerantBranches(t *testing.T) {
	// Since is well-formed but state is missing: parse error is set and
	// the timestamp is still recovered.
	ns := Parse(map[string]string{AnnState: `{"since":"2026-09-05T10:00:00Z"}`})
	if ns.State == nil || ns.State.ParseError == "" {
		t.Fatalf("missing state: %+v", ns.State)
	}
	want := time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)
	if !ns.State.Since.Equal(want) {
		t.Fatalf("since = %v, want %v", ns.State.Since, want)
	}

	// Well-formed state with a corrupt since is rejected as corrupt.
	ns = Parse(map[string]string{AnnState: `{"state":"requested","since":"not-a-time"}`})
	if ns.State == nil || !strings.Contains(ns.State.ParseError, "bad since") {
		t.Fatalf("bad since: %+v", ns.State)
	}
	if !ns.State.Since.IsZero() {
		t.Fatalf("bad since must stay zero, got %v", ns.State.Since)
	}
}

func TestParseExecBadAndConfirmedAt(t *testing.T) {
	ns := Parse(map[string]string{AnnExec: `{"issuedAt":"bad"}`})
	if ns.Exec == nil || ns.Exec.ParseError != "bad issuedAt" {
		t.Fatalf("bad issuedAt: %+v", ns.Exec)
	}

	issued := "2026-09-05T10:00:00Z"
	confirmed := "2026-09-05T10:05:00Z"
	ns = Parse(map[string]string{AnnExec: `{"issuedAt":"` + issued + `","bootId":"b","attempt":2,"executorPodUID":"p","confirmedAt":"` + confirmed + `"}`})
	if ns.Exec.ParseError != "" || ns.Exec.ConfirmedAt == nil {
		t.Fatalf("valid confirmedAt: %+v", ns.Exec)
	}
	if got := ns.Exec.ConfirmedAt.UTC().Format(time.RFC3339); got != confirmed {
		t.Fatalf("confirmedAt = %q, want %q", got, confirmed)
	}

	// A malformed confirmedAt is ignored (issuedAt still valid).
	ns = Parse(map[string]string{AnnExec: `{"issuedAt":"` + issued + `","confirmedAt":"bad"}`})
	if ns.Exec.ParseError != "" || ns.Exec.ConfirmedAt != nil {
		t.Fatalf("bad confirmedAt: %+v", ns.Exec)
	}
}

func TestParseUpdateRebootEligibleAndLastCheck(t *testing.T) {
	ui := ParseUpdate(map[string]string{
		AnnRebootEligible:  "202601010000",
		AnnUpdateLastCheck: "2026-09-05T12:00:00Z",
		AnnGoalMarker:      "202601010000",
	})
	if !ui.RebootEligiblePresent || ui.RebootEligibleParseErr != "" {
		t.Fatalf("valid reboot-eligible: %+v", ui)
	}
	if !ui.MarkerPresent || ui.MarkerParseErr != "" {
		t.Fatalf("valid marker: %+v", ui)
	}
	bad := ParseUpdate(map[string]string{AnnRebootEligible: "banana"})
	if !bad.RebootEligiblePresent || bad.RebootEligibleParseErr == "" {
		t.Fatalf("invalid reboot-eligible: %+v", bad)
	}
	badMarker := ParseUpdate(map[string]string{AnnGoalMarker: "banana"})
	if !badMarker.MarkerPresent || badMarker.MarkerParseErr == "" {
		t.Fatalf("invalid marker: %+v", badMarker)
	}
	if ParseUpdate(nil).LastCheckPresent {
		t.Fatal("absent last-check must be absent")
	}
}

func TestMarshalErrorAndExecValueConfirmed(t *testing.T) {
	if got := marshal(make(chan int)); got != "{}" {
		t.Fatalf("marshal(chan) = %q, want {}", got)
	}
	issued := time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)
	conf := issued.Add(5 * time.Minute)
	raw := ExecValue(ExecInfo{IssuedAt: issued, Attempt: 1, ConfirmedAt: &conf})
	if !strings.Contains(raw, `"confirmedAt":"2026-09-05T10:05:00Z"`) {
		t.Fatalf("confirmedAt missing: %s", raw)
	}
	if raw := ExecValue(ExecInfo{IssuedAt: issued}); strings.Contains(raw, "confirmedAt") {
		t.Fatalf("nil confirmedAt must be omitted: %s", raw)
	}
}

func TestPatchBuilders(t *testing.T) {
	now := time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)

	drain := ToDrainingPatch("9", now, "", true)
	ann := drain["metadata"].(map[string]any)["annotations"].(map[string]any)
	status, _ := ann[AnnStatus].(string)
	if !strings.Contains(status, `"cordonedPrev":true`) {
		t.Fatalf("draining status = %v", ann[AnnStatus])
	}
	if drain["spec"].(map[string]any)["unschedulable"] != true {
		t.Fatal("draining patch must cordon")
	}

	drainEmpty := ToDrainingPatch("9", now, `{"blockedBy":["ns/pdb"]}`, false)
	ann = drainEmpty["metadata"].(map[string]any)["annotations"].(map[string]any)
	if v, ok := ann[AnnStatus]; !ok || v != nil {
		t.Fatalf("empty merged status must delete key: %v, ok=%v", v, ok)
	}
}

func TestPatchBuildersStatusAndUncordon(t *testing.T) {
	now := time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)

	comp := ToCompletedPatch("9", now)["metadata"].(map[string]any)["annotations"].(map[string]any)
	if !strings.Contains(comp[AnnState].(string), `"completed"`) {
		t.Fatalf("completed patch: %v", comp)
	}

	failed := ToFailedPatch("9", now, "", "boom")["metadata"].(map[string]any)["annotations"].(map[string]any)
	if !strings.Contains(failed[AnnState].(string), `"failed"`) {
		t.Fatalf("failed patch: %v", failed)
	}
	if !strings.Contains(failed[AnnStatus].(string), `"error":"boom"`) {
		t.Fatalf("failed status: %v", failed[AnnStatus])
	}
	if statusOrNil("") != nil || statusOrNil("x") != "x" {
		t.Fatal("statusOrNil wrong")
	}

	issued := IssuedExecPatch("9", ExecInfo{IssuedAt: now})["metadata"].(map[string]any)["annotations"].(map[string]any)
	if issued[AnnExec] == nil {
		t.Fatal("issued exec patch missing exec")
	}

	sp := StatusPatch("9", `{"error":"old"}`, func(s *StatusInfo) { s.Error = "" })
	spAnn := sp["metadata"].(map[string]any)["annotations"].(map[string]any)
	if v, ok := spAnn[AnnStatus]; !ok || v != nil {
		t.Fatalf("empty status patch must delete key: %v", v)
	}
	sp2 := StatusPatch("9", `{"error":"old"}`, func(s *StatusInfo) { s.Error = "new" })
	if !strings.Contains(sp2["metadata"].(map[string]any)["annotations"].(map[string]any)[AnnStatus].(string), `"new"`) {
		t.Fatalf("status patch value: %v", sp2)
	}

	un := UncordonPatch("9")
	if un["spec"].(map[string]any)["unschedulable"] != false {
		t.Fatal("uncordon patch must uncordon")
	}
	if un["metadata"].(map[string]any)["resourceVersion"] != "9" {
		t.Fatal("uncordon patch rv")
	}

	clearEligible := ClearRebootEligiblePatch("9")["metadata"].(map[string]any)["annotations"].(map[string]any)
	if v, ok := clearEligible[AnnRebootEligible]; !ok || v != nil {
		t.Fatalf("clear reboot-eligible: %v", clearEligible)
	}
}

func TestGoalMoveBlockedByBranches(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		anns map[string]string
		want string
	}{
		{"absent", nil, ""},
		{"requested", map[string]string{AnnState: StateValue(Requested, now)}, ""},
		{"draining", map[string]string{AnnState: StateValue(Draining, now)}, "reboot in flight"},
		{"rebooting", map[string]string{AnnState: StateValue(Rebooting, now)}, "reboot in flight"},
		{"completed", map[string]string{AnnState: StateValue(Completed, now)}, "resting state"},
		{"failed", map[string]string{AnnState: StateValue(Failed, now)}, "resting state"},
		{"corrupt", map[string]string{AnnState: "{bad"}, "corrupt reboot state"},
	}
	for _, tc := range cases {
		if got := GoalMoveBlockedBy(tc.anns); got != tc.want {
			t.Errorf("%s: GoalMoveBlockedBy = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSupersedeGoalBuildBlockedAndCorrectGoalMismatch(t *testing.T) {
	now := time.Now()
	node := func(anns map[string]string) *kube.Node {
		n := &kube.Node{}
		n.Metadata.Name = "n1"
		n.Metadata.ResourceVersion = "1"
		n.Metadata.Annotations = anns
		return n
	}
	base := map[string]string{AnnNextKernel: "202601010000", AnnGoalMarker: "202601010000"}
	base[AnnState] = StateValue(Completed, now)
	if _, ok := SupersedeGoalBuild("202601010000", "202602020000")(node(base)); ok {
		t.Fatal("supersede must abort while completed")
	}
	if _, ok := CorrectGoalBuild("202601010000", "202602020000")(node(map[string]string{AnnNextKernel: "202603030000"})); ok {
		t.Fatal("correction must abort when value moved")
	}
}

func TestPatchTransitionRetriesExhaustedAndBadNode(t *testing.T) {
	f, creds := newFakeAndNode(t, "n1", map[string]string{AnnNextKernel: "1"})
	c, err := f.Client(creds.Dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// maxAttempts <= 0 defaults to 3; force conflicts every patch so the
	// loop exhausts and returns the still-conflicting error.
	err = PatchTransition(ctx, c, "n1", 0, func(n *kubeNode) (map[string]any, bool) {
		f.SetNodeReady("n1", true) // bump resourceVersion before patch
		return map[string]any{
			"metadata": map[string]any{
				"resourceVersion": n.Metadata.ResourceVersion,
				"annotations":     map[string]any{AnnNextKernel: "2"},
			},
		}, true
	})
	if err == nil || err == ErrAbort {
		t.Fatalf("conflict exhaustion err = %v", err)
	}

	if err := PatchTransition(ctx, c, "missing", 1, func(*kubeNode) (map[string]any, bool) {
		return nil, true
	}); err == nil {
		t.Fatal("missing node must fail")
	}

	// Non-conflict patch error is returned directly (inject after the read).
	if err := PatchTransition(ctx, c, "n1", 1, func(*kubeNode) (map[string]any, bool) {
		f.InjectFailure("/n1", 1)
		return map[string]any{"metadata": map[string]any{
			"resourceVersion": "1",
			"annotations":     map[string]any{AnnNextKernel: "3"},
		}}, true
	}); err == nil {
		t.Fatal("injected patch failure must fail")
	}
}

func TestEnqueueControllerBuildQuiescentAndGoalMoved(t *testing.T) {
	now := time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)
	n := &kube.Node{}
	n.Metadata.Name = "n1"
	n.Metadata.ResourceVersion = "1"
	goal := "202601010000"
	n.Metadata.Annotations = map[string]string{AnnNextKernel: goal}
	if _, ok := EnqueueControllerBuild(now, "req", goal, goal)(n); ok {
		t.Fatal("quiescent goal must not enqueue")
	}
	n.Metadata.Annotations = map[string]string{AnnNextKernel: "202602020000"}
	if _, ok := EnqueueControllerBuild(now, "req", goal, "202601010000")(n); ok {
		t.Fatal("moved goal must not enqueue")
	}
	n.Metadata.Annotations = map[string]string{AnnNextKernel: "banana"}
	if _, ok := EnqueueControllerBuild(now, "req", "banana", "202601010000")(n); ok {
		t.Fatal("malformed goal must not enqueue")
	}
}
