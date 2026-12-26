package mover

import (
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// How many bytes in a second are copied at least, whatever the disk says, and at most. One that is busy anyway must not hold a
// move up for good.
const (
	slowest = 8 << 20
	fastest = 4 << 30
)

// pace keeps the copying of files from taking the disk away from the container. A database stands still while its small writes
// wait behind a large copy. So this makes a small write itself now and then. While that takes much longer than when the disk is
// quiet, the copy gets half as fast each time, and otherwise a little faster, as TCP does it on a network.
type pace struct {
	probe  *os.File
	quiet  time.Duration // the shortest time that a write has taken so far: at the start the disk may be as busy as it gets
	speed  float64       // bytes in a second
	due    time.Time     // when the next bytes may go
	looked time.Time
}

func newPace(dir string) *pace {
	path := filepath.Join(dir, "pace")
	f, err := os.Create(path)
	if err != nil {
		return nil
	}
	os.Remove(path) // it needs no name
	p := &pace{probe: f, quiet: time.Second, speed: 64 << 20}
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
	p.looked = time.Now()
	took := p.looked.Sub(began)
	p.quiet = min(p.quiet, took)
	return took
}

func (p *pace) wait(bytes int) {
	if now := time.Now(); p.due.Before(now) {
		p.due = now // time in which nothing was copied is not made up for
	}
	p.due = p.due.Add(time.Duration(float64(bytes) / p.speed * float64(time.Second)))
	time.Sleep(time.Until(p.due))
	if time.Since(p.looked) > 50*time.Millisecond {
		p.judge(p.look())
	}
}

func (p *pace) judge(took time.Duration) {
	if took > max(3*p.quiet, 10*time.Millisecond) {
		p.speed = max(p.speed/2, slowest)
	} else {
		p.speed = min(p.speed*1.1, fastest)
	}
}
