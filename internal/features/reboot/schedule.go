package reboot

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/admission"
	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

// processScheduledReboots consumes due simplek8s.org/reboot-at annotations.
// Admission is the same shared check as POST /api/v1/reboots; the
// annotation is removed in the same conditional patch that writes the
// reboot lifecycle state. Not-yet-admittable schedules stay in place and
// emit a rate-limited Event explaining why.
func (f *Feature) processScheduledReboots(ctx context.Context, nodes []kube.Node, now time.Time) {
	present := make(map[string]bool, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		name := n.Metadata.Name
		present[name] = true
		raw, ok := n.Metadata.Annotations[nodestate.AnnSchedule]
		if !ok {
			f.forgetScheduleEvent(name)
			continue
		}
		sched, err := nodestate.ParseSchedule(raw)
		if err != nil {
			f.noteScheduleEvent(name, "invalid|"+raw, "RebootAtInvalid",
				fmt.Sprintf("invalid %s value %q: %v; the annotation is kept until fixed or removed",
					nodestate.AnnSchedule, raw, err), true)
			continue
		}
		if !sched.Due(now) {
			f.forgetScheduleEvent(name)
			continue
		}
		code, reason := f.admitter.Admit(ctx, name, admission.Options{
			By:  "reboot-at",
			Now: now,
			Prepare: func(fresh *kube.Node) (map[string]any, bool) {
				freshRaw, ok := fresh.Metadata.Annotations[nodestate.AnnSchedule]
				if !ok || freshRaw != raw {
					return nil, false
				}
				freshSched, err := nodestate.ParseSchedule(freshRaw)
				if err != nil || !freshSched.Due(now) {
					return nil, false
				}
				return map[string]any{nodestate.AnnSchedule: nil}, true
			},
		})
		if code != 0 {
			if code == http.StatusNotFound {
				f.forgetScheduleEvent(name) // node vanished after the list
				continue
			}
			f.noteScheduleEvent(name, fmt.Sprintf("held|%s|%d|%s", raw, code, reason), "RebootAtHeld",
				fmt.Sprintf("scheduled reboot held: %s; %s kept and retried", reason, nodestate.AnnSchedule), false)
			continue
		}
		f.forgetScheduleEvent(name)
		f.log.Info("scheduled reboot admitted", "node", name, "at", raw)
	}
	f.forgetScheduleEventsNotIn(present)
}

// noteScheduleEvent emits one Event per node per distinct invalid/held
// signature; a changed condition emits again and a resolved one re-arms
// through forgetScheduleEvent.
func (f *Feature) noteScheduleEvent(nodeName, sig, reason, message string, warning bool) {
	f.mu.Lock()
	if f.scheduleEvent[nodeName] == sig {
		f.mu.Unlock()
		return
	}
	f.scheduleEvent[nodeName] = sig
	f.mu.Unlock()
	f.event(nodeName, reason, message, warning)
}

func (f *Feature) forgetScheduleEvent(nodeName string) {
	f.mu.Lock()
	delete(f.scheduleEvent, nodeName)
	f.mu.Unlock()
}

func (f *Feature) forgetScheduleEventsNotIn(present map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range f.scheduleEvent {
		if !present[name] {
			delete(f.scheduleEvent, name)
		}
	}
}
