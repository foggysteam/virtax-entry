package mover

import (
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// slowest is how many bytes in a second are copied whatever the disk says. One that is busy anyway must not hold a move up.
const slowest = 16 << 20

// pace keeps the copying of files from taking the disk away from the container. A database stands still while its small writes
// wait behind a large copy. So this makes a small write itself now and then, and holds the copy back while that takes much
// longer than it did before the move.
type pace struct {
	probe       *os.File
	usual       time.Duration
	began, next time.Time
	copied      int64
}

func newPace(dir string) *pace {
	path := filepath.Join(dir, "pace")
	f, err := os.Create(path)
	if err != nil {
		return nil
	}
	os.Remove(path) // it needs no name
	p := &pace{probe: f}
	var took []time.Duration
	for range 9 {
		took = append(took, p.look())
	}
	slices.Sort(took)
	p.usual = took[len(took)/2]
	return p
}

// look says how long one small write takes to reach the disk now.
func (p *pace) look() time.Duration {
	began := time.Now()
	p.probe.WriteAt(make([]byte, page), 0)
	unix.Fdatasync(int(p.probe.Fd()))
	return time.Since(began)
}

func (p *pace) wait(bytes int) {
	if p.began.IsZero() {
		p.began = time.Now()
	}
	p.copied += int64(bytes)
	if time.Now().Before(p.next) {
		return
	}
	for p.look() > max(3*p.usual, 10*time.Millisecond) && float64(p.copied) > slowest*time.Since(p.began).Seconds() {
		time.Sleep(25 * time.Millisecond)
	}
	p.next = time.Now().Add(50 * time.Millisecond)
}
