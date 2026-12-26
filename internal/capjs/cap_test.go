package capjs

import (
	"testing"
	"time"
)

func TestSolverInvalidateIf(t *testing.T) {
	s := &Solver{pass: "fresh", passUntil: time.Now().Add(time.Hour)}
	s.InvalidateIf("stale")
	if s.pass != "fresh" {
		t.Fatalf("stale invalidation cleared fresh pass: %q", s.pass)
	}
	s.InvalidateIf("fresh")
	if s.pass != "" || !s.passUntil.IsZero() {
		t.Fatalf("matching invalidation did not clear pass: %q %v", s.pass, s.passUntil)
	}
}
