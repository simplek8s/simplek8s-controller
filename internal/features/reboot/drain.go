package reboot

import (
	"context"
	"fmt"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

// drainResult is the outcome of one drain cycle for a node.
type drainResult int

const (
	// drainPending: evictable pods remain; retry next cycle.
	drainPending drainResult = iota
	// drainDone: no evictable pods remain; transition to rebooting.
	drainDone
	// drainFailed: timeout or force-delete error; transition to failed.
	drainFailed
)

// runDrain performs one drain cycle for a draining node (M1 §3.5 step 4).
// It returns the result and, for drainFailed, the error text.
func (f *Feature) runDrain(ctx context.Context, node *kube.Node, st *nodestate.NodeState, allPods []kube.Pod, drainTimeout time.Duration) (drainResult, string) {
	now := f.cfg.Now()
	force := forceOf(st)
	if now.Sub(st.State.Since) >= drainTimeout {
		return drainFailed, fmt.Sprintf("drain timed out after %s", drainTimeout)
	}

	toEvict := f.collectEvictable(node, st, allPods)
	if len(toEvict) == 0 {
		return drainDone, ""
	}

	f.evictPods(ctx, toEvict, now, force)
	if force {
		if errMsg, failed := f.forceDeletePods(ctx, toEvict); failed {
			return drainFailed, errMsg
		}
	}
	return drainPending, ""
}

// collectEvictable selects the evictable pods on node, skipping and
// reporting managed pods that reappeared on the cordoned node after the
// drain started (node-bound).
func (f *Feature) collectEvictable(node *kube.Node, st *nodestate.NodeState, allPods []kube.Pod) []kube.Pod {
	var toEvict []kube.Pod
	for i := range allPods {
		p := &allPods[i]
		if p.Spec.NodeName != node.Metadata.Name {
			continue
		}
		if !evictable(p) {
			continue
		}
		// A managed pod that appears on the cordoned node after the drain
		// started cannot be moved by eviction: its owner (ReplicaSet,
		// Deployment, Job, ...) recreates it on the same node because the
		// pod template pins spec.nodeName, bypassing the scheduler and the
		// cordon. Evicting it again would only churn pods until the drain
		// timeout. Treat it as node-bound and skip it, like a DaemonSet pod:
		// the reboot will terminate it and its owner will recreate it after
		// the node comes back.
		if nodeBoundAfter(p, st.State.Since) {
			key := podKey(p)
			f.noteEvent("node-bound:"+node.Metadata.Name+":"+key, node.Metadata.Name, "DrainSkippedNodeBound",
				fmt.Sprintf("pod %s (owner %s) was recreated on the cordoned node after the drain started; treating it as node-bound and skipping it (the reboot will terminate it)", key, ownerKey(p)), true, true)
			continue
		}
		toEvict = append(toEvict, *p)
	}
	return toEvict
}

// evictPods attempts eviction of each evictable pod, applying the
// PDB-denied backoff tracking.
func (f *Feature) evictPods(ctx context.Context, toEvict []kube.Pod, now time.Time, force bool) {
	for i := range toEvict {
		p := &toEvict[i]
		if p.Metadata.Terminating() {
			continue // defensive: already going away (collectEvictable filters terminating pods)
		}
		if unmanaged(p) && !force {
			continue // blocks the drain until timeout (operator window)
		}
		key := p.Metadata.Namespace + "/" + p.Metadata.Name
		f.mu.Lock()
		ds := f.denied[key]
		backoff := denyBackoff(ds)
		f.mu.Unlock()
		if ds != nil && now.Sub(ds.lastAttempt) < backoff {
			continue // PDB-denied recently: backoff (PLAN.md §4.1 D19)
		}
		err := f.kube.Evict(ctx, p.Metadata.Namespace, p.Metadata.Name)
		f.mu.Lock()
		if kube.IsTooManyRequests(err) {
			if ds == nil {
				ds = &denyState{}
				f.denied[key] = ds
			}
			ds.count++
			ds.lastAttempt = now
		} else if err == nil || kube.IsNotFound(err) {
			delete(f.denied, key)
		}
		f.mu.Unlock()
	}
}

// forceDeletePods DELETEs remaining evictable pods (including unmanaged).
// Never removes finalizers (M1 §3.5).
func (f *Feature) forceDeletePods(ctx context.Context, toEvict []kube.Pod) (errMsg string, failed bool) {
	for i := range toEvict {
		p := &toEvict[i]
		if p.Metadata.Terminating() {
			continue
		}
		err := f.kube.DeletePod(ctx, p.Metadata.Namespace, p.Metadata.Name)
		if err != nil && !kube.IsNotFound(err) {
			return fmt.Sprintf("force-delete of %s/%s failed: %v", p.Metadata.Namespace, p.Metadata.Name, err), true
		}
	}
	return "", false
}

// nodeBoundAfter reports whether a managed pod was created on the node
// after the drain started. On a cordoned node the scheduler cannot place
// new pods; a fresh managed pod therefore came back from its owner with
// spec.nodeName pinned in the pod template (the nodeName bypasses the
// scheduler and the cordon). Eviction cannot make progress on it.
// The five-second allowance (nodeBoundAllowance) avoids classifying a pod
// created just before the drain started as node-bound: reboot-state.since
// has second precision while creationTimestamp comes from the API
// server's clock, so the margin also absorbs a few seconds of skew
// between the leader and the API server. A zero since (no valid drain
// start) classifies nothing.
func nodeBoundAfter(p *kube.Pod, since time.Time) bool {
	if since.IsZero() || unmanaged(p) {
		return false
	}
	created := p.Metadata.CreatedAt()
	if created.IsZero() {
		return false
	}
	return created.After(since.Add(nodeBoundAllowance))
}

// nodeBoundAllowance absorbs the truncation of reboot-state.since to whole
// seconds (~1s) plus a few seconds of clock skew between the leader and
// the API server.
const nodeBoundAllowance = 5 * time.Second

func podKey(p *kube.Pod) string {
	return p.Metadata.Namespace + "/" + p.Metadata.Name
}

func ownerKey(p *kube.Pod) string {
	if len(p.Metadata.OwnerReferences) == 0 {
		return "none"
	}
	o := p.Metadata.OwnerReferences[0]
	return o.Kind + "/" + o.Name
}

// denyBackoff grows 5s * 2^(count-1), capped at 60s (PLAN.md §4.1 D19).
func denyBackoff(ds *denyState) time.Duration {
	if ds == nil || ds.count == 0 {
		return 0
	}
	b := 5 * time.Second
	for i := 1; i < ds.count; i++ {
		b *= 2
		if b >= 60*time.Second {
			return 60 * time.Second
		}
	}
	return b
}

func forceOf(st *nodestate.NodeState) bool {
	if st.Request == nil || !st.Request.Present || st.Request.ParseError != "" {
		return false
	}
	return st.Request.Force
}
