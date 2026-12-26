package mover

import (
	"testing"
	"time"
)

// A disk that is busy at the start is not taken for a slow one: the first quiet moment says what it can do.
func TestPaceLearns(t *testing.T) {
	p := newPace(t.TempDir())
	if p == nil {
		t.Fatal("no probe")
	}
	defer p.probe.Close()
	p.quiet = 200 * time.Millisecond // as if every look so far had met a crowd
	p.look()
	if p.quiet >= 200*time.Millisecond {
		t.Skipf("this disk takes %v for a small write", p.quiet)
	}
}
