package mover

import (
	"testing"
	"time"
)

func TestPace(t *testing.T) {
	p := newPace(t.TempDir())
	if p == nil {
		t.Fatal("no probe")
	}
	defer p.probe.Close()

	// A disk that is busy at the start is not taken for a slow one: the first quiet moment says what it can do.
	p.quiet = 200 * time.Millisecond
	if p.look(); p.quiet >= 200*time.Millisecond {
		t.Skipf("this disk takes %v for a small write", p.quiet)
	}

	// It slows down at once, but never below the least, and speeds up again little by little.
	p.quiet = time.Millisecond
	for range 20 {
		p.judge(50 * time.Millisecond)
	}
	if p.speed != slowest {
		t.Errorf("on a disk that stays busy it copies %.0f bytes a second, not %d", p.speed, slowest)
	}
	looks := 0
	for p.speed < 1<<30 {
		p.judge(time.Millisecond)
		looks++
	}
	if after := time.Duration(looks) * 50 * time.Millisecond; after < time.Second || after > 5*time.Second {
		t.Errorf("on a disk that is quiet again it copies 1 GiB a second after %v", after)
	}

	// The speed is kept.
	p.speed, p.quiet = 100<<20, time.Second
	p.looked = time.Now().Add(time.Hour)
	began := time.Now()
	for range 20 {
		p.wait(1 << 20)
	}
	if took := time.Since(began); took < 180*time.Millisecond || took > time.Second {
		t.Errorf("20 MiB at 100 MiB a second took %v", took)
	}
}

// The first three are the passes over the files of a Postgres that wrote 5 GiB of its memory to its disk during the move.
func TestWorthMore(t *testing.T) {
	const mib = 1 << 20
	for _, x := range []struct {
		now, before int64
		want        bool
	}{
		{6467 * mib, 1 << 62, true},
		{4320 * mib, 6467 * mib, true},
		{562 * mib, 4320 * mib, true},
		{30 * mib, 562 * mib, false},
		{30 * mib, 1 << 62, false},
		{500 * mib, 562 * mib, false}, // it writes as fast as it is copied
		{4320 * mib, 100 * mib, false},
	} {
		if got := worthMore(x.now, x.before); got != x.want {
			t.Errorf("%d MiB after %d: %v", x.now/mib, x.before/mib, got)
		}
	}
}
