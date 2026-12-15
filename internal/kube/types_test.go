package kube

import (
	"testing"
	"time"
)

func TestObjectMetaCreatedAt(t *testing.T) {
	var m ObjectMeta
	if got := m.CreatedAt(); !got.IsZero() {
		t.Fatalf("CreatedAt() with nil timestamp = %v, want zero time", got)
	}
	zero := Time{}
	m.CreationTimestamp = &zero
	if got := m.CreatedAt(); !got.IsZero() {
		t.Fatalf("CreatedAt() with zero timestamp = %v, want zero time", got)
	}
	ts := time.Date(2026, 9, 5, 12, 0, 0, 123000000, time.UTC)
	kt := Time(ts)
	m.CreationTimestamp = &kt
	if got := m.CreatedAt(); !got.Equal(ts) {
		t.Fatalf("CreatedAt() = %v, want %v", got, ts)
	}
}
