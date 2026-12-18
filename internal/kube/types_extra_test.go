package kube

import (
	"testing"
	"time"
)

func TestTimeJSON(t *testing.T) {
	var tm Time
	if err := tm.UnmarshalJSON([]byte(`"2026-09-05T12:00:00.123456789Z"`)); err != nil {
		t.Fatalf("unmarshal nano: %v", err)
	}
	if got := time.Time(tm).UTC(); got.Year() != 2026 || got.Nanosecond() != 123456789 {
		t.Fatalf("unmarshaled time = %v", got)
	}
	if err := tm.UnmarshalJSON([]byte(`"2026-09-05T12:00:00Z"`)); err != nil {
		t.Fatalf("unmarshal rfc3339: %v", err)
	}
	if err := tm.UnmarshalJSON([]byte(`null`)); err != nil || !time.Time(tm).IsZero() {
		t.Fatalf("unmarshal null: %v, %v", tm, err)
	}
	if err := tm.UnmarshalJSON([]byte(`""`)); err != nil || !time.Time(tm).IsZero() {
		t.Fatalf("unmarshal empty: %v, %v", tm, err)
	}
	if err := tm.UnmarshalJSON([]byte(`"not-a-time"`)); err == nil {
		t.Fatal("want invalid time error")
	}
	if err := tm.UnmarshalJSON([]byte(`123`)); err == nil {
		t.Fatal("want unquoted time error")
	}

	zero, err := Time{}.MarshalJSON()
	if err != nil || string(zero) != "null" {
		t.Fatalf("zero MarshalJSON = %q, %v", zero, err)
	}
	ts := Time(time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC))
	raw, err := ts.MarshalJSON()
	if err != nil || string(raw) != `"2026-09-05T12:00:00Z"` {
		t.Fatalf("MarshalJSON = %q, %v", raw, err)
	}
}

func TestMicroTimeJSON(t *testing.T) {
	var mt MicroTime
	if err := mt.UnmarshalJSON([]byte(`"2026-09-05T12:00:00.123456Z"`)); err != nil {
		t.Fatalf("unmarshal micro: %v", err)
	}
	if got := mt.Time().UTC(); got.Nanosecond() != 123456000 {
		t.Fatalf("micro time = %v", got)
	}
	if err := mt.UnmarshalJSON([]byte(`"2026-09-05T12:00:00Z"`)); err != nil {
		t.Fatalf("unmarshal rfc3339: %v", err)
	}
	if err := mt.UnmarshalJSON([]byte(`"2026-09-05T12:00:00.123456789Z"`)); err != nil {
		t.Fatalf("unmarshal nano: %v", err)
	}
	if err := mt.UnmarshalJSON([]byte(`null`)); err != nil || !mt.Time().IsZero() {
		t.Fatalf("unmarshal null: %v, %v", mt, err)
	}
	if err := mt.UnmarshalJSON([]byte(`""`)); err != nil || !mt.Time().IsZero() {
		t.Fatalf("unmarshal empty: %v, %v", mt, err)
	}
	if err := mt.UnmarshalJSON([]byte(`"bad"`)); err == nil {
		t.Fatal("want invalid microtime error")
	}

	rawZero, err := MicroTime{}.MarshalJSON()
	if err != nil || string(rawZero) != "null" {
		t.Fatalf("zero MicroTime MarshalJSON = %q, %v", rawZero, err)
	}
	now := MicroTime(time.Date(2026, 9, 5, 12, 0, 0, 123456000, time.UTC))
	raw, err := now.MarshalJSON()
	if err != nil || string(raw) != `"2026-09-05T12:00:00.123456Z"` {
		t.Fatalf("MicroTime MarshalJSON = %q, %v", raw, err)
	}
	if !(MicroTime{}).Time().IsZero() {
		t.Fatal("zero MicroTime.Time() should be zero")
	}
}

func TestObjectMetaAndSimplePredicates(t *testing.T) {
	var m ObjectMeta
	if m.Terminating() {
		t.Fatal("zero ObjectMeta must not be terminating")
	}
	now := Time(time.Now())
	m.DeletionTimestamp = &now
	if !m.Terminating() {
		t.Fatal("deletion timestamp must report terminating")
	}

	var n Node
	if n.Ready() {
		t.Fatal("node without Ready condition must not be ready")
	}
	n.Status.Conditions = []NodeCondition{{Type: "MemoryPressure", Status: "True"}}
	if n.Ready() {
		t.Fatal("non-Ready condition must not count")
	}
	n.Status.Conditions = append(n.Status.Conditions, NodeCondition{Type: "Ready", Status: "False"})
	if n.Ready() {
		t.Fatal("Ready=False must not be ready")
	}
	n.Status.Conditions[1].Status = "True"
	if !n.Ready() {
		t.Fatal("Ready=True must be ready")
	}
	if n.IsControlPlane() {
		t.Fatal("nil labels must not be control plane")
	}
	n.Metadata.Labels = map[string]string{"other": "x"}
	if n.IsControlPlane() {
		t.Fatal("unrelated label must not be control plane")
	}
	n.Metadata.Labels["node-role.kubernetes.io/control-plane"] = ""
	if !n.IsControlPlane() {
		t.Fatal("control-plane label present")
	}

	var p Pod
	if p.Running() {
		t.Fatal("empty pod must not be Running")
	}
	p.Status.Phase = "Running"
	if !p.Running() {
		t.Fatal("Running pod")
	}
}

func TestLabelSelectorMatches(t *testing.T) {
	var nilSel *LabelSelector
	if !nilSel.Matches(nil) {
		t.Fatal("nil selector matches everything")
	}
	sel := &LabelSelector{MatchLabels: map[string]string{"app": "web"}}
	if !sel.Matches(map[string]string{"app": "web"}) {
		t.Fatal("matchLabels should match")
	}
	if sel.Matches(map[string]string{"app": "db"}) {
		t.Fatal("matchLabels mismatch should not match")
	}
	reqSel := &LabelSelector{MatchExpressions: []SelectorReq{{Key: "tier", Operator: "Exists"}}}
	if !reqSel.Matches(map[string]string{"tier": "x"}) || reqSel.Matches(nil) {
		t.Fatal("Exists expression mismatch")
	}
	bad := &LabelSelector{MatchExpressions: []SelectorReq{{Key: "missing", Operator: "Exists"}}}
	if bad.Matches(map[string]string{"other": "x"}) {
		t.Fatal("unsatisfied expression should not match")
	}
}

func TestMatchRequirementOperators(t *testing.T) {
	labels := map[string]string{"k": "a"}
	cases := []struct {
		req  SelectorReq
		want bool
	}{
		{SelectorReq{Key: "k", Operator: "In", Values: []string{"a", "b"}}, true},
		{SelectorReq{Key: "k", Operator: "In", Values: []string{"b"}}, false},
		{SelectorReq{Key: "missing", Operator: "In", Values: []string{"a"}}, false},
		{SelectorReq{Key: "k", Operator: "NotIn", Values: []string{"a"}}, false},
		{SelectorReq{Key: "k", Operator: "NotIn", Values: []string{"b"}}, true},
		{SelectorReq{Key: "missing", Operator: "NotIn", Values: []string{"a"}}, true},
		{SelectorReq{Key: "k", Operator: "Exists"}, true},
		{SelectorReq{Key: "missing", Operator: "Exists"}, false},
		{SelectorReq{Key: "k", Operator: "DoesNotExist"}, false},
		{SelectorReq{Key: "missing", Operator: "DoesNotExist"}, true},
		{SelectorReq{Key: "k", Operator: "Equals", Values: []string{"a"}}, true},
		{SelectorReq{Key: "missing", Operator: "Equals", Values: []string{"a"}}, false},
		{SelectorReq{Key: "k", Operator: "NotEquals", Values: []string{"a"}}, false},
		{SelectorReq{Key: "k", Operator: "NotEquals", Values: []string{"b"}}, true},
	}
	for _, tc := range cases {
		if got := matchRequirement(tc.req, labels); got != tc.want {
			t.Errorf("matchRequirement(%+v) = %v, want %v", tc.req, got, tc.want)
		}
	}
}
