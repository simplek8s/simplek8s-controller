package kubetest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kube"
)

func newTestFake(t *testing.T) *FakeAPI {
	t.Helper()
	f := NewFakeAPI()
	t.Cleanup(f.Close)
	return f
}

func doReq(t *testing.T, f *FakeAPI, method, path, body string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, f.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, resp.Header, b
}

func doJSON(t *testing.T, f *FakeAPI, method, path, body string) (int, map[string]any) {
	t.Helper()
	code, _, b := doReq(t, f, method, path, body)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s %s: decode %q: %v", method, path, b, err)
	}
	return code, m
}

func assertEqual(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func assertStatus(t *testing.T, f *FakeAPI, method, path, body string, want int) {
	t.Helper()
	if code, m := doJSON(t, f, method, path, body); code != want {
		t.Fatalf("%s %s = %d (%v), want %d", method, path, code, m, want)
	}
}

func TestNodeHelpers(t *testing.T) {
	f := newTestFake(t)
	anns := map[string]string{"simplek8s.org/next-kernel": "202601010000"}
	labels := map[string]string{"role": "worker"}
	f.SetNode("n1", anns, false, labels, "uid-1")

	n, ok := f.GetNode("n1")
	if !ok {
		t.Fatal("node n1 missing")
	}
	md := n["metadata"].(map[string]any)
	assertEqual(t, md["name"], "n1")
	assertEqual(t, md["uid"], "uid-1")
	assertEqual(t, md["annotations"].(map[string]any)["simplek8s.org/next-kernel"], "202601010000")
	assertEqual(t, md["labels"].(map[string]any)["role"], "worker")
	assertEqual(t, n["spec"].(map[string]any)["unschedulable"], false)
	conds := n["status"].(map[string]any)["conditions"].([]any)
	assertEqual(t, conds[0].(map[string]any)["status"], "True")

	md["name"] = "mutated"
	if again, _ := f.GetNode("n1"); again["metadata"].(map[string]any)["name"] != "n1" {
		t.Fatal("GetNode did not return a copy")
	}
	if _, ok := f.GetNode("missing"); ok {
		t.Fatal("missing node returned ok")
	}

	assertEqual(t, f.NodeAnnotation("n1", "simplek8s.org/next-kernel"), "202601010000")
	assertEqual(t, f.NodeAnnotation("n1", "absent"), "")
	assertEqual(t, f.NodeAnnotation("missing", "absent"), "")

	f.SetNodeReady("n1", false)
	n, _ = f.GetNode("n1")
	conds = n["status"].(map[string]any)["conditions"].([]any)
	assertEqual(t, conds[0].(map[string]any)["status"], "False")
	f.SetNodeReady("n1", true)
	n, _ = f.GetNode("n1")
	conds = n["status"].(map[string]any)["conditions"].([]any)
	assertEqual(t, conds[0].(map[string]any)["status"], "True")
	f.SetNodeReady("missing", true)

	f.SetNodeInfo("n1", "6.1.0", "amd64")
	n, _ = f.GetNode("n1")
	info := n["status"].(map[string]any)["nodeInfo"].(map[string]any)
	assertEqual(t, info["kernelVersion"], "6.1.0")
	assertEqual(t, info["architecture"], "amd64")
	f.SetNodeInfo("missing", "6.1.0", "amd64")

	f.RemoveNode("n1")
	if _, ok := f.GetNode("n1"); ok {
		t.Fatal("node n1 still present after RemoveNode")
	}
}

func TestNodeListAndGetRoutes(t *testing.T) {
	f := newTestFake(t)
	f.SetNode("n1", nil, true, nil, "uid-1")
	f.SetNode("n2", nil, false, nil, "uid-2")

	code, m := doJSON(t, f, http.MethodGet, "/api/v1/nodes", "")
	assertEqual(t, code, 200)
	assertEqual(t, m["kind"], "NodeList")
	items := m["items"].([]any)
	assertEqual(t, len(items), 2)

	code, m = doJSON(t, f, http.MethodGet, "/api/v1/nodes/n1", "")
	assertEqual(t, code, 200)
	assertEqual(t, m["metadata"].(map[string]any)["uid"], "uid-1")

	code, m = doJSON(t, f, http.MethodGet, "/api/v1/nodes/nope", "")
	assertEqual(t, code, 404)
	assertEqual(t, m["reason"], "NotFound")

	assertStatus(t, f, http.MethodPost, "/api/v1/nodes/n1", "{}", 404)
	assertStatus(t, f, http.MethodGet, "/unknown", "", 404)
}

func TestPatchNodeRoutes(t *testing.T) {
	f := newTestFake(t)
	f.SetNode("n1", map[string]string{"a": "1"}, true, map[string]string{"role": "worker"}, "uid-1")
	n, _ := f.GetNode("n1")
	rv := n["metadata"].(map[string]any)["resourceVersion"].(string)
	f.TraceBody = func(path string, body []byte) {
		if path != "/api/v1/nodes/n1" || len(body) == 0 {
			t.Fatalf("unexpected trace: %q %q", path, body)
		}
	}

	assertStatus(t, f, http.MethodPatch, "/api/v1/nodes/missing", `{"spec":{"unschedulable":false}}`, 404)
	assertStatus(t, f, http.MethodPatch, "/api/v1/nodes/n1", `{`, 400)
	assertStatus(t, f, http.MethodPatch, "/api/v1/nodes/n1",
		`{"metadata":{"resourceVersion":"999"}}`, 409)

	body := `{"metadata":{"resourceVersion":"` + rv + `","labels":{"rack":"r1"},"annotations":null},"spec":{"unschedulable":false}}`
	code, m := doJSON(t, f, http.MethodPatch, "/api/v1/nodes/n1", body)
	assertEqual(t, code, 200)
	md := m["metadata"].(map[string]any)
	assertEqual(t, md["labels"].(map[string]any)["rack"], "r1")
	if _, ok := md["annotations"]; ok {
		t.Fatal("null annotation patch did not delete annotations")
	}
	assertEqual(t, m["spec"].(map[string]any)["unschedulable"], false)
	if md["resourceVersion"] == rv {
		t.Fatal("patch did not bump resourceVersion")
	}

	code, m = doJSON(t, f, http.MethodPatch, "/api/v1/nodes/n1", `{"metadata":{"labels":{"zone":"z1"}}}`)
	assertEqual(t, code, 200)
	assertEqual(t, m["metadata"].(map[string]any)["labels"].(map[string]any)["zone"], "z1")

	code, m = doJSON(t, f, http.MethodPatch, "/api/v1/nodes/n1", `{"spec":{"unschedulable":true}}`)
	assertEqual(t, code, 200)
	assertEqual(t, m["spec"].(map[string]any)["unschedulable"], true)
}

func TestPodsAndPDBListAndHelpers(t *testing.T) {
	f := newTestFake(t)
	f.AddPod(&Pod{
		Name: "p1", Namespace: "ns", NodeName: "n1", Phase: "Running",
		Created: time.Unix(1700000000, 0), Labels: map[string]string{"app": "a"},
		Annotations: map[string]string{"x": "y"}, Owners: []string{"DaemonSet"},
		Terminating: true, GracePeriod: 30,
	})
	f.AddPod(&Pod{Name: "p2", Namespace: "ns", NodeName: "n2", Phase: "Pending"})
	f.AddPDB(&PDB{
		Name: "pdb1", Namespace: "ns", Allowed: 2,
		Selector: &kube.LabelSelector{MatchLabels: map[string]string{"app": "a"}},
	})

	code, m := doJSON(t, f, http.MethodGet, "/api/v1/pods", "")
	assertEqual(t, code, 200)
	assertEqual(t, m["kind"], "PodList")
	items := m["items"].([]any)
	assertEqual(t, len(items), 2)
	p1 := items[0].(map[string]any)
	md := p1["metadata"].(map[string]any)
	assertEqual(t, md["name"], "p1")
	if md["creationTimestamp"] == nil || md["deletionTimestamp"] == nil {
		t.Fatalf("expected timestamps, got %v", md)
	}
	assertEqual(t, md["ownerReferences"].([]any)[0].(map[string]any)["kind"], "DaemonSet")
	assertEqual(t, p1["spec"].(map[string]any)["nodeName"], "n1")
	assertEqual(t, p1["status"].(map[string]any)["phase"], "Running")
	p2 := items[1].(map[string]any)
	if _, ok := p2["metadata"].(map[string]any)["creationTimestamp"]; ok {
		t.Fatal("zero Created should not emit creationTimestamp")
	}

	code, m = doJSON(t, f, http.MethodGet, "/apis/policy/v1/poddisruptionbudgets", "")
	assertEqual(t, code, 200)
	assertEqual(t, m["kind"], "PodDisruptionBudgetList")
	pdb := m["items"].([]any)[0].(map[string]any)
	assertEqual(t, pdb["metadata"].(map[string]any)["name"], "pdb1")
	assertEqual(t, pdb["status"].(map[string]any)["disruptionsAllowed"], float64(2))

	f.RemovePod("ns", "p1")
	f.RemovePod("ns", "absent")
	if len(f.pods) != 1 || f.pods[0].Name != "p2" {
		t.Fatalf("unexpected pods after RemovePod: %v", f.pods)
	}
	f.AddPod(&Pod{Name: "p3", Namespace: "ns"})
	f.RemovePod("ns", "p3")
	if len(f.pods) != 1 {
		t.Fatalf("expected 1 pod, got %d", len(f.pods))
	}
}

func TestDeletePodRoutes(t *testing.T) {
	f := newTestFake(t)
	f.AddPod(&Pod{Name: "p1", Namespace: "ns"})
	f.AddPod(&Pod{Name: "p2", Namespace: "ns"})

	code, m := doJSON(t, f, http.MethodDelete, "/api/v1/namespaces/ns/pods/p1", "")
	assertEqual(t, code, 200)
	assertEqual(t, m["status"], "Success")
	if len(f.pods) != 1 || f.pods[0].Name != "p2" {
		t.Fatalf("unexpected pods after delete route: %v", f.pods)
	}

	assertStatus(t, f, http.MethodDelete, "/api/v1/namespaces/ns/pods/p2/extra", "", 404)
	assertStatus(t, f, http.MethodDelete, "/api/v1/namespaces/ns/other/p2", "", 404)
	assertStatus(t, f, http.MethodGet, "/api/v1/namespaces/ns/pods", "", 404)
}

func TestEvictionRoutes(t *testing.T) {
	f := newTestFake(t)
	f.AddPod(&Pod{Name: "p1", Namespace: "ns", Phase: "Running"})
	f.AddPod(&Pod{Name: "p2", Namespace: "ns", Phase: "Running"})

	code, m := doJSON(t, f, http.MethodPost, "/api/v1/namespaces/ns/pods/p1/eviction", `{}`)
	assertEqual(t, code, 200)
	assertEqual(t, m["status"], "Success")
	if !f.pods[0].Terminating {
		t.Fatal("accepted eviction did not mark pod terminating")
	}

	f.EvictDeny = func(ns, pod string) bool { return ns == "ns" && pod == "p2" }
	code, m = doJSON(t, f, http.MethodPost, "/api/v1/namespaces/ns/pods/p2/eviction", `{}`)
	assertEqual(t, code, 429)
	assertEqual(t, m["reason"], "TooManyRequests")

	f.EvictDeny = nil
	f.PodGone = func(ns, pod string) bool { return ns == "ns" && pod == "gone" }
	code, m = doJSON(t, f, http.MethodPost, "/api/v1/namespaces/ns/pods/gone/eviction", `{}`)
	assertEqual(t, code, 404)
	assertEqual(t, m["reason"], "NotFound")

	f.PodGone = nil
	code, _ = doJSON(t, f, http.MethodPost, "/api/v1/namespaces/ns/pods/ghost/eviction", `{}`)
	assertEqual(t, code, 200)
	assertStatus(t, f, http.MethodPost, "/api/v1/namespaces/ns/eviction", `{}`, 404)
	assertStatus(t, f, http.MethodPost, "/api/v1/namespaces/ns/pods/eviction", `{}`, 404)
}

func TestEventRoutes(t *testing.T) {
	f := newTestFake(t)
	code, m := doJSON(t, f, http.MethodPost, "/api/v1/namespaces/default/events",
		`{"reason":"Started","message":"hi"}`)
	assertEqual(t, code, 200)
	md := m["metadata"].(map[string]any)
	assertEqual(t, md["name"], "event-1")
	if md["resourceVersion"] == nil {
		t.Fatal("event missing resourceVersion")
	}

	code, m = doJSON(t, f, http.MethodPost, "/api/v1/namespaces/default/events", `{"reason":"Done"}`)
	assertEqual(t, code, 200)
	assertEqual(t, m["metadata"].(map[string]any)["name"], "event-2")

	evs := f.Events()
	assertEqual(t, len(evs), 2)
	assertEqual(t, evs[0]["reason"], "Started")

	assertStatus(t, f, http.MethodPost, "/api/v1/namespaces/default/events", `{`, 400)
	assertStatus(t, f, http.MethodPost, "/api/v1/namespaces/default/other", `{}`, 404)
}

func TestConfigMapHelpersAndGet(t *testing.T) {
	f := newTestFake(t)
	f.SetConfigMap("ns", "cm", map[string]string{"k": "v"})

	data := f.ConfigMapData("ns", "cm")
	assertEqual(t, data, map[string]string{"k": "v"})
	data["k"] = "mutated"
	assertEqual(t, f.ConfigMapData("ns", "cm"), map[string]string{"k": "v"})
	if f.ConfigMapData("ns", "missing") != nil {
		t.Fatal("missing ConfigMapData should be nil")
	}

	code, m := doJSON(t, f, http.MethodGet, "/api/v1/namespaces/ns/configmaps/cm", "")
	assertEqual(t, code, 200)
	assertEqual(t, m["data"].(map[string]any)["k"], "v")
	assertEqual(t, m["metadata"].(map[string]any)["namespace"], "ns")
	assertEqual(t, m["metadata"].(map[string]any)["name"], "cm")

	assertStatus(t, f, http.MethodGet, "/api/v1/namespaces/ns/configmaps/missing", "", 404)
	assertStatus(t, f, http.MethodGet, "/api/v1/namespaces/ns/configmaps/cm/extra", "", 404)
	assertStatus(t, f, http.MethodGet, "/api/v1/namespaces/ns/configmaps", "", 404)

	f.RemoveConfigMap("ns", "cm")
	assertStatus(t, f, http.MethodGet, "/api/v1/namespaces/ns/configmaps/cm", "", 404)
}

func TestConfigMapCreateRoutes(t *testing.T) {
	f := newTestFake(t)
	code, m := doJSON(t, f, http.MethodPost, "/api/v1/namespaces/ns/configmaps",
		`{"metadata":{"name":"cm"},"data":{"k":"v"}}`)
	assertEqual(t, code, 200)
	assertEqual(t, m["data"].(map[string]any)["k"], "v")
	assertEqual(t, m["metadata"].(map[string]any)["name"], "cm")
	assertEqual(t, m["metadata"].(map[string]any)["resourceVersion"], "1")

	assertStatus(t, f, http.MethodPost, "/api/v1/namespaces/ns/configmaps",
		`{"metadata":{"name":"cm"},"data":{"k":"v2"}}`, 409)
	assertStatus(t, f, http.MethodPost, "/api/v1/namespaces/ns/configmaps", `{`, 400)
	assertStatus(t, f, http.MethodPost, "/api/v1/namespaces/ns/configmaps", `{"data":{"k":"v"}}`, 200)
}

func TestConfigMapUpdateRoutes(t *testing.T) {
	f := newTestFake(t)
	f.SetConfigMap("ns", "cm", map[string]string{"k": "v"})
	code, m := doJSON(t, f, http.MethodGet, "/api/v1/namespaces/ns/configmaps/cm", "")
	assertEqual(t, code, 200)
	rv := m["metadata"].(map[string]any)["resourceVersion"].(string)

	assertStatus(t, f, http.MethodPut, "/api/v1/namespaces/ns/configmaps/missing",
		`{"data":{"k":"x"}}`, 404)
	assertStatus(t, f, http.MethodPut, "/api/v1/namespaces/ns/configmaps/cm/extra",
		`{"data":{"k":"x"}}`, 404)
	assertStatus(t, f, http.MethodPut, "/api/v1/namespaces/ns/configmaps/cm", `{`, 400)
	assertStatus(t, f, http.MethodPut, "/api/v1/namespaces/ns/configmaps/cm",
		`{"metadata":{"resourceVersion":"999"},"data":{"k":"x"}}`, 409)

	f.ConfigMapConflicts = 1
	assertStatus(t, f, http.MethodPut, "/api/v1/namespaces/ns/configmaps/cm",
		`{"metadata":{"resourceVersion":"`+rv+`"},"data":{"k":"x"}}`, 409)
	assertEqual(t, f.ConfigMapConflicts, 0)

	code, m = doJSON(t, f, http.MethodPut, "/api/v1/namespaces/ns/configmaps/cm",
		`{"metadata":{"resourceVersion":"`+rv+`"},"data":{"k":"x","n":"1"}}`)
	assertEqual(t, code, 200)
	assertEqual(t, m["data"].(map[string]any)["k"], "x")
	assertEqual(t, f.ConfigMapData("ns", "cm"), map[string]string{"k": "x", "n": "1"})

	code, m = doJSON(t, f, http.MethodPut, "/api/v1/namespaces/ns/configmaps/cm",
		`{"data":{"k":"y"}}`)
	assertEqual(t, code, 200)
	assertEqual(t, m["data"].(map[string]any)["k"], "y")
}

func TestConfigMapDeleteRoutes(t *testing.T) {
	f := newTestFake(t)
	f.SetConfigMap("ns", "cm", map[string]string{"k": "v"})

	code, m := doJSON(t, f, http.MethodDelete, "/api/v1/namespaces/ns/configmaps/cm", "")
	assertEqual(t, code, 200)
	assertEqual(t, m["status"], "Success")
	assertStatus(t, f, http.MethodDelete, "/api/v1/namespaces/ns/configmaps/cm", "", 404)
	assertStatus(t, f, http.MethodDelete, "/api/v1/namespaces/ns/configmaps/cm/extra", "", 404)
	assertStatus(t, f, http.MethodPut, "/api/v1/namespaces/ns/other/cm", "{}", 404)
	assertStatus(t, f, http.MethodDelete, "/api/v1/namespaces/ns/other/x", "", 404)
}

func TestLeasePathParts(t *testing.T) {
	cases := []struct {
		path string
		ns   string
		name string
		ok   bool
	}{
		{"apis/coordination.k8s.io/v1/namespaces/ns/leases/l1", "ns", "l1", true},
		{"apis/coordination.k8s.io/v1/namespaces/ns/leases", "ns", "", true},
		{"apis/coordination.k8s.io/v1/namespaces/ns/leases/", "ns", "", true},
		{"apis/coordination.k8s.io/v1/namespaces/ns/leases/l1/extra", "ns", "l1/extra", true},
		{"apis/coordination.k8s.io/v1/namespaces/ns", "", "", false},
		{"short", "", "", false},
	}
	for _, tc := range cases {
		ns, name, ok := leasePathParts(tc.path)
		assertEqual(t, []any{ns, name, ok}, []any{tc.ns, tc.name, tc.ok})
	}
}

func TestLeaseRoutes(t *testing.T) {
	f := newTestFake(t)
	base := "/apis/coordination.k8s.io/v1/namespaces/ns"

	assertStatus(t, f, http.MethodGet, base+"/leases/l1", "", 404)

	code, m := doJSON(t, f, http.MethodPost, base+"/leases",
		`{"metadata":{"name":"l1","namespace":"ns"},"spec":{"holderIdentity":"h1"}}`)
	assertEqual(t, code, 200)
	assertEqual(t, m["metadata"].(map[string]any)["resourceVersion"], "1")
	assertStatus(t, f, http.MethodPost, base+"/leases",
		`{"metadata":{"name":"l1","namespace":"ns"}}`, 409)
	assertStatus(t, f, http.MethodPost, base+"/leases", `{`, 400)
	assertStatus(t, f, http.MethodPost, base+"/leases",
		`{"metadata":{"namespace":"ns"}}`, 200)
	assertStatus(t, f, http.MethodPost, base+"/leases/l1",
		`{"metadata":{"namespace":"ns"}}`, 409)

	code, m = doJSON(t, f, http.MethodGet, base+"/leases/l1", "")
	assertEqual(t, code, 200)
	assertEqual(t, m["spec"].(map[string]any)["holderIdentity"], "h1")
	assertStatus(t, f, http.MethodGet, base, "", 404)
	assertStatus(t, f, http.MethodDelete, base+"/leases/l1", "", 404)

	l, ok := f.Lease("ns", "l1")
	if !ok {
		t.Fatal("Lease ns/l1 missing")
	}
	assertEqual(t, l["metadata"].(map[string]any)["name"], "l1")
	if _, ok := f.Lease("ns", "missing"); ok {
		t.Fatal("missing lease returned ok")
	}

	assertStatus(t, f, http.MethodPut, base+"/leases/missing", `{`, 400)
	assertStatus(t, f, http.MethodPut, base+"/leases/missing",
		`{"metadata":{"name":"missing"}}`, 404)
	assertStatus(t, f, http.MethodPut, base+"/leases/l1", `{`, 400)
	assertStatus(t, f, http.MethodPut, base+"/leases/l1",
		`{"metadata":{"name":"l1","resourceVersion":"999"}}`, 409)

	code, m = doJSON(t, f, http.MethodPut, base+"/leases/l1",
		`{"metadata":{"name":"l1","namespace":"ns","resourceVersion":"1"},"spec":{"holderIdentity":"h2"}}`)
	assertEqual(t, code, 200)
	assertEqual(t, m["spec"].(map[string]any)["holderIdentity"], "h2")

	code, m = doJSON(t, f, http.MethodPut, base+"/leases/l1",
		`{"metadata":{"name":"l1","namespace":"ns"},"spec":{"holderIdentity":"h3"}}`)
	assertEqual(t, code, 200)
	assertEqual(t, m["spec"].(map[string]any)["holderIdentity"], "h3")
}

func TestFailureInjectionAndDelay(t *testing.T) {
	f := newTestFake(t)
	f.SetNode("n1", nil, false, nil, "uid-1")

	f.InjectFailure("/api/v1/nodes", 1)
	code, hdr, b := doReq(t, f, http.MethodGet, "/api/v1/nodes", "")
	assertEqual(t, code, 503)
	assertEqual(t, hdr.Get("Retry-After"), "0")
	var e map[string]any
	if err := json.Unmarshal(b, &e); err != nil {
		t.Fatalf("decode failure body: %v", err)
	}
	assertEqual(t, e["reason"], "ServiceUnavailable")
	assertStatus(t, f, http.MethodGet, "/api/v1/nodes", "", 200)

	f.InjectFailure("/api/v1/nodes", 1)
	f.InjectFailure("/api/v1/nodes", 1)
	assertStatus(t, f, http.MethodGet, "/api/v1/nodes", "", 503)
	assertStatus(t, f, http.MethodGet, "/api/v1/nodes", "", 503)
	assertStatus(t, f, http.MethodGet, "/api/v1/nodes", "", 200)

	f.FailNext["/direct"] = 1
	assertEqual(t, f.takeFail("/direct"), 1)
	assertEqual(t, f.takeFail("/direct"), 0)
	f.FailNext["/zero"] = 0
	assertEqual(t, f.takeFail("/zero"), 0)

	f.DelayNext["/api/v1/nodes"] = 5 * time.Millisecond
	assertEqual(t, f.delay("/api/v1/nodes"), 5*time.Millisecond)
	assertEqual(t, f.delay("/other"), time.Duration(0))
	start := time.Now()
	assertStatus(t, f, http.MethodGet, "/api/v1/nodes", "", 200)
	if time.Since(start) < 5*time.Millisecond {
		t.Fatal("delay was not applied")
	}
}

func TestMergePatchAndHelpers(t *testing.T) {
	m, ok := asAnyMap(map[string]any{"a": 1})
	if !ok || m["a"] != 1 {
		t.Fatal("asAnyMap map[string]any failed")
	}
	m, ok = asAnyMap(map[string]string{"a": "1"})
	if !ok || m["a"] != "1" {
		t.Fatal("asAnyMap map[string]string failed")
	}
	if _, ok = asAnyMap("nope"); ok {
		t.Fatal("asAnyMap string should fail")
	}
	if _, ok = asAnyMap(nil); ok {
		t.Fatal("asAnyMap nil should fail")
	}

	got := mergePatch(
		map[string]any{"a": 1, "b": "x", "m": map[string]any{"a": 1, "b": 2}},
		map[string]any{"b": nil, "m": map[string]any{"b": nil, "c": 3}},
	)
	want := map[string]any{"a": 1, "m": map[string]any{"a": 1, "c": 3}}
	assertEqual(t, got, want)

	got = mergePatch(
		map[string]any{"m": "scalar", "s": map[string]string{"a": "1"}},
		map[string]any{"m": map[string]any{"a": 1}, "s": map[string]any{"b": "2"}, "n": 4},
	)
	want = map[string]any{
		"m": map[string]any{"a": 1},
		"s": map[string]any{"a": "1", "b": "2"},
		"n": 4,
	}
	assertEqual(t, got, want)

	assertEqual(t, cmData(map[string]any{"data": map[string]any{"a": "1", "b": 2}}),
		map[string]string{"a": "1"})
	assertEqual(t, cmData(map[string]any{}), map[string]string{})
	assertEqual(t, cmData(map[string]any{"data": nil}), map[string]string{})
}

func TestWriteJSONAndHTTPError(t *testing.T) {
	w := httptest.NewRecorder()
	writeJSON(w, map[string]any{"ok": true})
	assertEqual(t, w.Code, 200)
	assertEqual(t, w.Header().Get("Content-Type"), "application/json")
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode writeJSON: %v", err)
	}
	assertEqual(t, m["ok"], true)

	w = httptest.NewRecorder()
	httpError(w, 418, "Teapot", "short and stout")
	assertEqual(t, w.Code, 418)
	assertEqual(t, w.Header().Get("Content-Type"), "application/json")
	m = nil
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode httpError: %v", err)
	}
	assertEqual(t, m["reason"], "Teapot")
	assertEqual(t, m["code"], float64(418))
}

func newTestClient(t *testing.T) (*FakeAPI, *kube.Client) {
	t.Helper()
	creds, err := MakeCreds(t)
	if err != nil {
		t.Fatalf("MakeCreds: %v", err)
	}
	for _, name := range []string{"token", "ca.crt"} {
		if _, err := os.Stat(creds.Dir + "/" + name); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
	f := newTestFake(t)
	cl, err := f.Client(creds.Dir)
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	if _, err := f.Client(t.TempDir() + "/missing"); err == nil {
		t.Fatal("Client with missing creds dir should fail")
	}
	return f, cl
}

func TestClientNodeVerbs(t *testing.T) {
	f, cl := newTestClient(t)
	ctx := context.Background()
	f.SetNode("n1", nil, false, nil, "uid-1")

	n, err := cl.GetNode(ctx, "n1")
	if err != nil || n.Metadata.Name != "n1" {
		t.Fatalf("GetNode: %v %+v", err, n)
	}
	if _, err := cl.GetNode(ctx, "missing"); !kube.IsNotFound(err) {
		t.Fatalf("GetNode missing err = %v", err)
	}
	nodes, err := cl.ListNodes(ctx)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("ListNodes: %v %+v", err, nodes)
	}
	if err := cl.PatchNode(ctx, "n1", map[string]any{
		"metadata": map[string]any{"resourceVersion": n.Metadata.ResourceVersion},
		"spec":     map[string]any{"unschedulable": true},
	}); err != nil {
		t.Fatalf("PatchNode: %v", err)
	}
}

func TestClientWorkloadVerbs(t *testing.T) {
	f, cl := newTestClient(t)
	ctx := context.Background()
	f.AddPod(&Pod{Name: "p1", Namespace: "ns", NodeName: "n1", Phase: "Running"})
	f.AddPDB(&PDB{Name: "pdb1", Namespace: "ns", Allowed: 1})

	pods, err := cl.ListPods(ctx)
	if err != nil || len(pods) != 1 {
		t.Fatalf("ListPods: %v %+v", err, pods)
	}
	pdbs, err := cl.ListPDBs(ctx)
	if err != nil || len(pdbs) != 1 {
		t.Fatalf("ListPDBs: %v %+v", err, pdbs)
	}
	if err := cl.Evict(ctx, "ns", "p1"); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if err := cl.DeletePod(ctx, "ns", "p1"); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}

	f.SetConfigMap("ns", "cm", map[string]string{"k": "v"})
	cm, err := cl.GetConfigMap(ctx, "ns", "cm")
	if err != nil || cm.Data["k"] != "v" {
		t.Fatalf("GetConfigMap: %v %+v", err, cm)
	}
	if err := cl.DeleteConfigMap(ctx, "ns", "cm"); err != nil {
		t.Fatalf("DeleteConfigMap: %v", err)
	}
	if err := cl.CreateEvent(ctx, "default", &kube.Event{Reason: "Started"}); err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
}

func TestClientLeaseVerbs(t *testing.T) {
	_, cl := newTestClient(t)
	ctx := context.Background()
	lease := &kube.Lease{}
	lease.Metadata.Namespace = "ns"
	lease.Metadata.Name = "l1"
	lease.Spec.HolderIdentity = "h1"
	if err := cl.CreateLease(ctx, lease); err != nil {
		t.Fatalf("CreateLease: %v", err)
	}
	got, err := cl.GetLease(ctx, "ns", "l1")
	if err != nil || got.Spec.HolderIdentity != "h1" {
		t.Fatalf("GetLease: %v %+v", err, got)
	}
	got.Metadata.ResourceVersion = "stale"
	err = cl.UpdateLease(ctx, got)
	if err == nil {
		t.Fatal("UpdateLease stale rv should fail")
	}
	if coded, ok := err.(*kube.StatusError); !ok || coded.Code != 409 {
		t.Fatalf("UpdateLease stale err = %v", err)
	}
	fresh, err := cl.GetLease(ctx, "ns", "l1")
	if err != nil {
		t.Fatalf("GetLease fresh: %v", err)
	}
	fresh.Spec.HolderIdentity = "h2"
	if err := cl.UpdateLease(ctx, fresh); err != nil {
		t.Fatalf("UpdateLease: %v", err)
	}
}
