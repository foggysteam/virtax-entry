package land

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A machine has to fetch each page of memory from its host the first time it uses it, which takes most of the time of a
// restore. So the agent fetches as much as the restore will need while the container still runs elsewhere. It has to hold on
// to it until then: memory that is free for two seconds goes back to the host. The host takes whole blocks only, of 2 MiB or
// more. So what is freed for the restore is freed with holes: one page of each such block stays here until the end.
type warmth struct {
	mu     sync.Mutex
	parts  [][]byte
	spent  [][]byte        // they still hold a page here and there
	blocks map[uint64]bool // of the machine's memory, that have such a page
}

const (
	part = 4 << 20
	page = 4 << 10
	// 2 MiB, in pages
	block = 512
)

func (w *warmth) gather(bytes, leave, need int64) {
	victim("1000")
	w.mu.Lock()
	need -= int64(len(w.parts)) * part
	w.mu.Unlock()
	if meminfo("MemFree")-leave < need {
		// The container's files, just written, are in memory as well. They are worth less than what the restore needs.
		unix.Sync()
		os.WriteFile("/proc/sys/vm/drop_caches", []byte("1"), 0)
	}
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

// held is how much there is.
func (w *warmth) held() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return int64(len(w.parts)) * part
}

// spend frees this much of it, for something that needs memory now. It says whether there was any.
func (w *warmth) spend(bytes int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	any := len(w.parts) > 0
	for ; bytes > 0 && len(w.parts) > 0; bytes -= part {
		b := w.parts[len(w.parts)-1]
		w.parts = w.parts[:len(w.parts)-1]
		w.hollow(b)
		w.spent = append(w.spent, b)
	}
	if len(w.parts) == 0 {
		victim("0")
	}
	return any
}

// hollow frees b, but for the first page it has in each block that has none yet.
func (w *warmth) hollow(b []byte) {
	if w.blocks == nil {
		w.blocks = map[uint64]bool{}
	}
	from := 0
	for i, at := range frames(b) {
		if n := at / block; at != 0 && !w.blocks[n] {
			w.blocks[n] = true
			if i > from {
				unix.Madvise(b[from*page:i*page], unix.MADV_DONTNEED)
			}
			from = i + 1
		}
	}
	if from*page < len(b) {
		unix.Madvise(b[from*page:], unix.MADV_DONTNEED)
	}
}

// frames says where in the machine's memory each page of b is, or 0 for one that is nowhere.
func frames(b []byte) []uint64 {
	at := make([]uint64, len(b)/page)
	f, err := os.Open("/proc/self/pagemap")
	if err != nil {
		return at
	}
	defer f.Close()
	raw := make([]byte, 8*len(at))
	f.ReadAt(raw, int64(uintptr(unsafe.Pointer(&b[0]))/page*8))
	for i := range at {
		if entry := binary.LittleEndian.Uint64(raw[8*i:]); entry>>63 == 1 {
			at[i] = entry & (1<<55 - 1)
		}
	}
	return at
}

// feed frees the warmed memory while a restore uses it up, until stop is called. There is always a little more free than there
// was at the start: what was free then is with the host already, and would have to be fetched.
func (w *warmth) feed(free func() int64) (stop func()) {
	const more = 24 << 20
	start, end, ended := free(), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for {
			if short := start + more - free(); short > 0 && w.spend(short) {
				continue
			}
			select {
			case <-end:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	return func() { close(end); <-ended }
}

// giveBack frees what the move needed and the container does not: what is left of the warmed memory, and the checkpoint. It
// takes its time. The host takes back everything that was freed in the last two seconds at once, and while it does both have
// no processor left for the container: on a small server that is 0.2 seconds for each 30 MiB.
func (w *warmth) giveBack() {
	pause := func() {
		for range 20 {
			if meminfo("MemAvailable") < 64<<20 {
				return // somebody needs it now
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	w.mu.Lock()
	all := append(w.parts, w.spent...)
	w.parts, w.spent, w.blocks = nil, nil, nil
	w.mu.Unlock()
	victim("0")
	for i, b := range all {
		n := 0
		for _, at := range frames(b) {
			if at != 0 {
				n++
			}
		}
		unix.Munmap(b)
		if n > block || i%8 == 7 {
			pause()
		}
	}
	files, _ := filepath.Glob(at("images", "*", "*"))
	for _, name := range files {
		f, err := os.OpenFile(name, os.O_WRONLY, 0)
		if err != nil {
			continue
		}
		var st unix.Stat_t
		unix.Fstat(int(f.Fd()), &st)
		for start, left := int64(0), st.Blocks*512; left > 0 && start < st.Size; start += part {
			// A file with holes is freed sooner: only what is really there costs time.
			before := st.Blocks
			unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, start, part)
			unix.Fstat(int(f.Fd()), &st)
			if freed := (before - st.Blocks) * 512; freed > 0 {
				left -= freed
				pause()
			}
		}
		f.Close()
	}
	unix.Unmount(at("images"), unix.MNT_DETACH)
}

// victim says how much rather than others the kernel should end this process when memory runs out. While it holds memory
// that is good for nothing but speed, that must never cost the container its life. The agent starts again, and holds none.
func victim(score string) {
	os.WriteFile("/proc/self/oom_score_adj", []byte(score), 0)
}
