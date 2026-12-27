// Package planrefs guards the repo's design-doc cross-references.
//
// Code comments (and docs/build-file comments) point at PLAN.md sections
// (`PLAN.md §3.4`), at per-era decision-log entries (`PLAN.md §4.5 D13`,
// `M6 D13`) and at open TODO.md items. PLAN.md section numbers are stable
// by convention (AGENTS.md), but they did drift once already — when the
// historical plans (PLAN-M1/M2/M3/M5/M6.md) were folded into PLAN.md —
// and that merge left ~120 orphaned references behind in comments.
//
// The guard (planrefs_test.go) fails when a reference can no longer be
// resolved in the working tree, so a future renumbering breaks `make
// test` instead of rotting silently. Era-tagged references (`M2 §3.6`,
// `M6 D13`) point at the historical plans kept in git history
// (AGENTS.md): they are immutable and are not checked.
package planrefs
