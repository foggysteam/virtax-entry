package mover

import (
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// slowest is how many bytes in a second are copied whatever the disk says. One that is busy anyway must not hold a move up.
const slowest = 16 << 20

// pace keeps the copying of files from taking the disk away from the container. A database stands still while its small writes
// wait behind a large copy. So this makes a small write itself now and then, and holds the copy back while that takes much
// longer than it does when the disk is quiet.
type pace struct {
	probe       *os.File
	quiet       time.Duration // the shortest time that a write has taken so far: at the start the disk may be as busy as it gets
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
	p := &pace{probe: f, quiet: time.Second}
	for range 9 {
		p.look()
	}
	return p
}

// look says how long one small write takes to reach the disk now.
func (p *pace) look() time.Duration {
	began := time.Now()
	p.probe.WriteAt(make([]byte, page), 0)
	unix.Fdatasync(int(p.probe.Fd()))
	took := time.Since(began)
	p.quiet = min(p.quiet, took)
	return took
}

func (p *pace) wait(bytes int) {
	if p.began.IsZero() {
		p.began = time.Now()
	}
	p.copied += int64(bytes)
	if time.Now().Before(p.next) {
		return
	}
	for p.look() > max(3*p.quiet, 10*time.Millisecond) && float64(p.copied) > slowest*time.Since(p.began).Seconds() {
		time.Sleep(25 * time.Millisecond)
	}
	p.next = time.Now().Add(50 * time.Millisecond)
}
