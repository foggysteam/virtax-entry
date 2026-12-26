package land

import (
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// While something uses memory, there is always some free, and never much. In the end nothing more is let go.
func TestFeed(t *testing.T) {
	w := &warmth{}
	const all = 100
	for range all {
		b, err := unix.Mmap(-1, 0, part, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
		if err != nil {
			t.Fatal(err)
		}
		w.parts = append(w.parts, b)
	}
	held := func() int64 {
		w.mu.Lock()
		defer w.mu.Unlock()
		return int64(len(w.parts)) * part
	}
	const before = 10 << 20
	var used atomic.Int64
	free := func() int64 { return before + all*part - held() - used.Load() }
	stop := w.feed(free)
	time.Sleep(50 * time.Millisecond)
	for range 60 {
		used.Add(part)
		time.Sleep(5 * time.Millisecond)
		if now := free(); now < before+32<<20 || now > before+80<<20 {
			t.Fatalf("with %d MiB used, %d MiB are free, after %d at the start", used.Load()>>20, now>>20, int64(before)>>20)
		}
	}
	stop()
	left := held()
	used.Add(20 * part)
	time.Sleep(20 * time.Millisecond)
	if held() != left {
		t.Error("it goes on after the end")
	}
	w.spend(1 << 40)

	// Without anything to give, it ends all the same.
	w.feed(func() int64 { return 0 })()
}
