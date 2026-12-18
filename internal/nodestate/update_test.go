package nodestate

import (
	"context"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/kubetest"
)

func TestParseUpdate(t *testing.T) {
	cases := []struct {
		name     string
		anns     map[string]string
		present  bool
		value    string
		parseErr bool
		url      string
	}{
		{"absent", map[string]string{}, false, "", false, ""},
		{"present", map[string]string{AnnNextKernel: "202608291203"}, true, "202608291203", false, ""},
		{"invalid", map[string]string{AnnNextKernel: "banana"}, true, "banana", true, ""},
		{"both", map[string]string{AnnNextKernel: "202601010000", AnnUpdateURL: "https://x"}, true, "202601010000", false, "https://x"},
		{"url-only", map[string]string{AnnUpdateURL: "https://y"}, false, "", false, "https://y"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ui := ParseUpdate(tc.anns)
			if ui.NextKernelPresent != tc.present {
				t.Fatalf("present = %v, want %v", ui.NextKernelPresent, tc.present)
			}
			if ui.NextKernel != tc.value {
				t.Fatalf("value = %q, want %q", ui.NextKernel, tc.value)
			}
			if (ui.NextKernelParseErr != "") != tc.parseErr {
				t.Fatalf("parseErr = %q, want set=%v", ui.NextKernelParseErr, tc.parseErr)
			}
			if ui.UpdateURL != tc.url {
				t.Fatalf("url = %q, want %q", ui.UpdateURL, tc.url)
			}
		})
	}
}

func TestPreconds(t *testing.T) {
	checkPrecondAbsentAndAnchor(t)
	checkPrecondGoalMarkers(t)
	checkPrecondValue(t)
}

func precondSet(v string) *UpdateInfo {
	return &UpdateInfo{NextKernelPresent: true, NextKernel: v}
}

func checkPrecondAbsentAndAnchor(t *testing.T) {
	absent := &UpdateInfo{}
	if !PrecondAbsent(absent) || PrecondAbsent(precondSet("1")) {
		t.Fatal("PrecondAbsent wrong")
	}
	q := PrecondAnchor("202601010000")
	if !q(absent) || !q(precondSet("202601010000")) || q(precondSet("202602020000")) {
		t.Fatal("PrecondAnchor wrong")
	}
}

func checkPrecondGoalMarkers(t *testing.T) {
	q := PrecondAnchor("202601010000")
	// A pinned goal freezes the quiescent anchor too (decision 35); an
	// unknown (absent or malformed) marker is not a pin.
	pinned := ParseUpdate(map[string]string{AnnNextKernel: "202601010000", AnnGoalMarker: "202602020000"})
	if q(pinned) || !GoalIsPinned(pinned) || GoalIsManaged(pinned) {
		t.Fatal("PrecondAnchor must refuse a pinned goal")
	}
	managed := ParseUpdate(map[string]string{AnnNextKernel: "202601010000", AnnGoalMarker: "202601010000"})
	if !q(managed) || GoalIsPinned(managed) || !GoalIsManaged(managed) {
		t.Fatal("PrecondAnchor must allow a managed goal")
	}
	unknown := ParseUpdate(map[string]string{AnnNextKernel: "202601010000", AnnGoalMarker: "banana"})
	if !q(unknown) || GoalIsPinned(unknown) || GoalIsManaged(unknown) {
		t.Fatal("PrecondAnchor must allow an unknown (malformed) marker")
	}
}

func checkPrecondValue(t *testing.T) {
	absent := &UpdateInfo{}
	p := PrecondValue("7")
	if p(absent) || p(precondSet("6")) || !p(precondSet("7")) {
		t.Fatal("PrecondValue wrong")
	}
}

func TestNextKernelBuild(t *testing.T) {
	node := &kube.Node{}
	node.Metadata.Name = "n1"
	node.Metadata.ResourceVersion = "42"
	node.Metadata.Annotations = map[string]string{}

	patch, ok := NextKernelBuild("202601010000", PrecondAbsent)(node)
	if !ok {
		t.Fatal("want ok for absent node")
	}
	md := patch["metadata"].(map[string]any)
	if md["resourceVersion"] != "42" {
		t.Fatalf("resourceVersion = %v, want 42", md["resourceVersion"])
	}
	ann := md["annotations"].(map[string]any)
	if ann[AnnNextKernel] != "202601010000" {
		t.Fatalf("annotation = %v", ann[AnnNextKernel])
	}
	// The goal marker rides in the same patch (PLAN.md §3.6).
	if ann[AnnGoalMarker] != "202601010000" {
		t.Fatalf("marker = %v, want 202601010000", ann[AnnGoalMarker])
	}

	node.Metadata.Annotations = map[string]string{AnnNextKernel: "999"}
	if _, ok := NextKernelBuild("202601010000", PrecondAbsent)(node); ok {
		t.Fatal("want abort when annotation present")
	}
}

func TestNextKernelPatchTransition(t *testing.T) {
	f := kubetest.NewFakeAPI()
	t.Cleanup(f.Close)
	f.SetNode("n1", nil, false, nil, "uid-n1")
	creds, err := kubetest.MakeCreds(t)
	if err != nil {
		t.Fatal(err)
	}
	c, err := f.Client(creds.Dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Bootstrap anchor on an absent annotation.
	if err := PatchTransition(ctx, c, "n1", 3, NextKernelBuild("202601010000", PrecondAbsent)); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if got := f.NodeAnnotation("n1", AnnNextKernel); got != "202601010000" {
		t.Fatalf("next-kernel = %q", got)
	}

	// Operator pin is never clobbered: the precondition no longer holds,
	// the transition aborts without writing.
	if err := PatchTransition(ctx, c, "n1", 3, NextKernelBuild("202602020000", PrecondAbsent)); err != ErrAbort {
		t.Fatalf("want ErrAbort, got %v", err)
	}
	if got := f.NodeAnnotation("n1", AnnNextKernel); got != "202601010000" {
		t.Fatalf("operator pin clobbered: %q", got)
	}

	// Staging anchor over a quiescent (== running) value succeeds.
	if err := PatchTransition(ctx, c, "n1", 3, NextKernelBuild("202602020000", PrecondAnchor("202601010000"))); err != nil {
		t.Fatalf("staging anchor: %v", err)
	}
	if got := f.NodeAnnotation("n1", AnnNextKernel); got != "202602020000" {
		t.Fatalf("next-kernel = %q", got)
	}

	// Staging anchor over a held (!= running) value aborts.
	if err := PatchTransition(ctx, c, "n1", 3, NextKernelBuild("202603030000", PrecondAnchor("202601010000"))); err != ErrAbort {
		t.Fatalf("want ErrAbort, got %v", err)
	}
	if got := f.NodeAnnotation("n1", AnnNextKernel); got != "202602020000" {
		t.Fatalf("held value clobbered: %q", got)
	}

	// Reset anchors back to running only while the value still matches.
	if err := PatchTransition(ctx, c, "n1", 3, NextKernelBuild("202601010000", PrecondValue("202602020000"))); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if got := f.NodeAnnotation("n1", AnnNextKernel); got != "202601010000" {
		t.Fatalf("next-kernel = %q", got)
	}
	if got := f.NodeAnnotation("n1", AnnGoalMarker); got != "202601010000" {
		t.Fatalf("marker = %q, want the same value", got)
	}
}

// TestSupersedeGoalBuild covers decision 35: only a managed goal may be
// moved, and a concurrent operator edit turns it into a pin and aborts.
func TestSupersedeGoalBuild(t *testing.T) {
	node := func(anns map[string]string) *kube.Node {
		n := &kube.Node{}
		n.Metadata.Name = "n1"
		n.Metadata.ResourceVersion = "7"
		n.Metadata.Annotations = anns
		return n
	}
	cases := []struct {
		name string
		anns map[string]string
		ok   bool
	}{
		{"managed", map[string]string{AnnNextKernel: "202601010000", AnnGoalMarker: "202601010000"}, true},
		{"pinned", map[string]string{AnnNextKernel: "202601010000", AnnGoalMarker: "202512120000"}, false},
		{"unknown-absent-marker", map[string]string{AnnNextKernel: "202601010000"}, false},
		{"unknown-corrupt-marker", map[string]string{AnnNextKernel: "202601010000", AnnGoalMarker: "banana"}, false},
		{"goal-moved", map[string]string{AnnNextKernel: "202602020000", AnnGoalMarker: "202602020000"}, false},
		{"absent", map[string]string{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patch, ok := SupersedeGoalBuild("202601010000", "202608291203")(node(tc.anns))
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if !ok {
				return
			}
			ann := patch["metadata"].(map[string]any)["annotations"].(map[string]any)
			if ann[AnnNextKernel] != "202608291203" || ann[AnnGoalMarker] != "202608291203" {
				t.Fatalf("patch = %v, want both keys at 202608291203", ann)
			}
		})
	}
}

// TestCorrectGoalDeletesBothKeys: the safe-state deletion removes the
// marker with the goal (never leaving a marker naming a deleted goal).
func TestCorrectGoalDeletesBothKeys(t *testing.T) {
	n := &kube.Node{}
	n.Metadata.Name = "n1"
	n.Metadata.ResourceVersion = "9"
	n.Metadata.Annotations = map[string]string{
		AnnNextKernel: "202601010000", AnnGoalMarker: "202601010000",
	}
	patch, ok := CorrectGoalBuild("202601010000", "")(n)
	if !ok {
		t.Fatal("want correction to delete")
	}
	ann := patch["metadata"].(map[string]any)["annotations"].(map[string]any)
	if v, present := ann[AnnNextKernel]; !present || v != nil {
		t.Fatalf("next-kernel = %v, want nil", v)
	}
	if v, present := ann[AnnGoalMarker]; !present || v != nil {
		t.Fatalf("marker = %v, want nil", v)
	}
	// A non-empty target rewrites both to the target.
	patch, ok = CorrectGoalBuild("202601010000", "202602020000")(n)
	if !ok {
		t.Fatal("want correction to rewrite")
	}
	ann = patch["metadata"].(map[string]any)["annotations"].(map[string]any)
	if ann[AnnNextKernel] != "202602020000" || ann[AnnGoalMarker] != "202602020000" {
		t.Fatalf("patch = %v", ann)
	}
}

func TestUpdateLastCheckBuild(t *testing.T) {
	occ := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	node := func(anns map[string]string) *kube.Node {
		n := &kube.Node{}
		n.Metadata.Name = "w1"
		n.Metadata.ResourceVersion = "1"
		n.Metadata.Annotations = anns
		return n
	}
	cases := []struct {
		name  string
		anns  map[string]string
		claim bool
	}{
		{"absent", map[string]string{}, true},
		{"older", map[string]string{AnnUpdateLastCheck: "2026-09-05T10:00:00Z"}, true},
		{"unparseable", map[string]string{AnnUpdateLastCheck: "garbage"}, true},
		{"equal", map[string]string{AnnUpdateLastCheck: "2026-09-05T12:00:00Z"}, false},
		{"newer", map[string]string{AnnUpdateLastCheck: "2026-09-05T12:02:00Z"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patch, ok := UpdateLastCheckBuild(occ)(node(tc.anns))
			if ok != tc.claim {
				t.Fatalf("claim = %v, want %v", ok, tc.claim)
			}
			if ok {
				anns, _ := patch["metadata"].(map[string]any)["annotations"].(map[string]any)
				if anns[AnnUpdateLastCheck] != "2026-09-05T12:00:00Z" {
					t.Fatalf("patch claims %v", anns[AnnUpdateLastCheck])
				}
			}
		})
	}
	// ParseUpdate surfaces presence + raw value; parsing is the writer's job.
	ui := ParseUpdate(map[string]string{AnnUpdateLastCheck: "2026-09-05T12:00:00Z"})
	if !ui.LastCheckPresent || ui.LastCheck != "2026-09-05T12:00:00Z" {
		t.Fatalf("LastCheck = %+v", ui)
	}
	if ui := ParseUpdate(map[string]string{}); ui.LastCheckPresent {
		t.Fatal("absent claim must read as absent")
	}
}
