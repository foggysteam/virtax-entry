package land

import (
	"runtime"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// A machine has to fetch each page of memory from its host the first time it uses it, which takes most of the time of a
// restore. So the agent fetches as much as the restore will need while the container still runs elsewhere. It has to hold on
// to it until then: memory that is free for two seconds goes back to the host.
type warmth struct {
	mu    sync.Mutex
	parts [][]byte
}

const part = 32 << 20

func (w *warmth) gather(bytes, leave int64) {
	count := min(bytes, meminfo("MemFree")-leave) / part
	var next atomic.Int64
	var all sync.WaitGroup
	for range runtime.NumCPU() {
		all.Go(func() {
			for next.Add(1) <= count {
				b, err := unix.Mmap(-1, 0, part, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_POPULATE)
				if err != nil {
					return
				}
				w.mu.Lock()
				w.parts = append(w.parts, b)
				w.mu.Unlock()
			}
		})
	}
	all.Wait()
}

// spend frees this much of it, for something that needs memory now.
func (w *warmth) spend(bytes int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for ; bytes > 0 && len(w.parts) > 0; bytes -= part {
		unix.Munmap(w.parts[len(w.parts)-1])
		w.parts = w.parts[:len(w.parts)-1]
	}
}
