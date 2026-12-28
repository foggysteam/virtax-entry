package mirror

import (
	"bytes"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Follower knows which parts of large files were written, so that only those have to be read again. A database keeps its
// tables in files of 1 GiB, and to read one for the few pages that changed takes seconds if it is not in memory.
//
// The kernel's tracing says when a page of a file becomes dirty. A page that is dirty already says nothing when it is written
// again. So before a file is read, all its dirty pages are written to the disk: whatever is written from then on makes them
// dirty anew, and is heard of. Writes that go past the page cache, and all that changes a file without writing to it, have
// events of their own. Whenever anything is not certain, such as an event that was lost, the file is read as a whole.
type Follower struct {
	at    string // its directory in tracefs
	pipe  *os.File
	stop  chan struct{}
	ended sync.WaitGroup

	mu     sync.Mutex
	filter string
	files  map[uint64]map[owner]*written // by inode number, which is all that the kernel's events tell
	rest   []byte                        // the beginning of a line
	err    error                         // once something is wrong, all is unknown from then on
}

// owner is a file in one of the trees. Files on two disks can have the same number, and one directory can be in the container twice.
// What the kernel tells of a number goes to all that have it, and each has to be read again.
type owner struct {
	tree int
	Inode
}

type written struct {
	all    bool
	blocks map[int64]bool
	again  *written // to be read once more in the pass after
}

const (
	large   = 32 << 20 // smaller files are read as a whole
	several = 32       // files that the kernel is asked for by number. If there are more, it tells of all
	tracing = "/sys/kernel/tracing/instances"
)

// What changes a file of ext4, the only file system that this was tried with.
var events = []string{"writeback/writeback_dirty_folio", "iomap/iomap_dio_rw_begin", "iomap/iomap_dio_complete", "ext4/ext4_truncate_enter", "ext4/ext4_fallocate_enter",
	"ext4/ext4_punch_hole", "ext4/ext4_zero_range", "ext4/ext4_collapse_range", "ext4/ext4_insert_range"}

// Follow begins with no file at all. The name is what Unfollow needs to end it if this program cannot.
func Follow(name string) (*Follower, error) {
	Unfollow(name)
	f := &Follower{at: filepath.Join(tracing, name), stop: make(chan struct{}), files: map[uint64]map[owner]*written{}}
	if err := os.Mkdir(f.at, 0o700); err != nil {
		return nil, err
	}
	err := f.set("buffer_size_kb", fmt.Sprint(max(512, 64<<10/runtime.NumCPU())))
	if err == nil {
		// By its number, because os.Open would wait for what is to be read and not return in between.
		var fd int
		if fd, err = unix.Open(filepath.Join(f.at, "trace_pipe"), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0); err == nil {
			f.pipe = os.NewFile(uintptr(fd), "trace_pipe")
		}
	}
	if err != nil {
		Unfollow(name)
		return nil, err
	}
	f.ended.Go(func() {
		for {
			select {
			case <-f.stop:
				return
			case <-time.After(50 * time.Millisecond):
				f.mu.Lock()
				f.hear()
				f.mu.Unlock()
			}
		}
	})
	return f, nil
}

// Unfollow removes what a Follower and a Disk of this name have left in the kernel. It would go on for ever.
func Unfollow(name string) {
	os.Remove(filepath.Join(tracing, name))
	forgetDisk(name)
}

func (f *Follower) Close() {
	close(f.stop)
	f.ended.Wait()
	f.pipe.Close()
	os.Remove(f.at)
}

func (f *Follower) set(file, value string) error {
	return os.WriteFile(filepath.Join(f.at, file), []byte(value), 0)
}

// add listens for one more file. Its events count from when this returns.
func (f *Follower) add(o owner) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.files[o.Ino] == nil {
		f.files[o.Ino] = map[owner]*written{}
	}
	if f.files[o.Ino][o] == nil {
		f.files[o.Ino][o] = &written{blocks: map[int64]bool{}}
	}
	filter := "0"
	if len(f.files) <= several {
		var which []string
		for n := range f.files {
			which = append(which, fmt.Sprintf("ino == %d", n))
		}
		slices.Sort(which)
		filter = strings.Join(which, " || ")
	}
	if filter == f.filter {
		return f.err
	}
	f.filter = filter
	for _, e := range events { // the kernel puts a new filter in the place of the old one without a gap
		f.err = errors.Join(f.err, f.set("events/"+e+"/filter", filter), f.set("events/"+e+"/enable", "1"))
	}
	return f.err
}

// take returns the parts of a file that were written since it was asked last, or false if they are not known.
func (f *Follower) take(o owner) (map[int64]bool, bool) {
	f.catchUp()
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.files[o.Ino][o]
	if w == nil || f.err != nil {
		return nil, false
	}
	if f.files[o.Ino][o] = w.again; w.again == nil {
		f.files[o.Ino][o] = &written{blocks: map[int64]bool{}}
	}
	return w.blocks, !w.all
}

func (f *Follower) touched(o owner) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.files[o.Ino][o]
	return w != nil && (f.err != nil || w.all || len(w.blocks) > 0)
}

// catchUp hears of all that was written until now, and makes sure that nothing was lost.
func (f *Follower) catchUp() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hear()
	if f.err == nil {
		f.err = f.lost()
	}
}

func (f *Follower) hear() {
	buf := make([]byte, 64<<10)
	for f.err == nil {
		n, err := unix.Read(int(f.pipe.Fd()), buf)
		if err == unix.EINTR {
			continue
		} else if err == unix.EAGAIN || err == nil && n == 0 {
			break
		} else if err != nil {
			f.err = err
			return
		}
		all := append(f.rest, buf[:n]...)
		for {
			line, more, ok := bytes.Cut(all, []byte("\n"))
			if !ok {
				break
			}
			if err := f.note(string(line)); err != nil {
				f.err = err
				return
			}
			all = more
		}
		f.rest = append([]byte(nil), all...)
	}
}

// lost says whether events were written over before they were read, or not written at all.
func (f *Follower) lost() error {
	cpus, _ := filepath.Glob(filepath.Join(f.at, "per_cpu/cpu*/stats"))
	if len(cpus) == 0 {
		return errors.New("the kernel does not say whether events were lost")
	}
	for _, cpu := range cpus {
		stats, err := os.ReadFile(cpu)
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(stats)) {
			what, n, _ := strings.Cut(strings.TrimSpace(line), ": ")
			if (what == "overrun" || what == "commit overrun" || what == "dropped events") && n != "0" {
				return fmt.Errorf("%s: %s", what, n)
			}
		}
	}
	return nil
}

// note understands one event, such as
//
//	python3-33460   [002] d..1.   971.017975: writeback_dirty_folio: bdi 253:0: ino=102536 index=768
//	python3-33460   [001] .....   971.019362: iomap_dio_complete: dev 253:1 ino 0x19088 size 0x6400000 offset 0xfa2000 flags DIRECT aio 0 error 0 ret 8192
func (f *Follower) note(line string) error {
	if strings.Contains(line, "LOST") {
		return errors.New("events were lost")
	}
	// The program's name comes first, and can be anything. What follows its first ": " after the time stamp cannot.
	what, rest := "", ""
	for _, e := range events {
		name := e[strings.IndexByte(e, '/')+1:]
		if i := strings.LastIndex(line, ": "+name+": "); i >= 0 {
			what, rest = name, line[i+len(name)+4:]
		}
	}
	if what == "" {
		return fmt.Errorf("an event that is not known: %q", line)
	}
	value := func(key string) (int64, bool) {
		for _, sep := range []string{" ", "="} {
			if _, v, ok := strings.Cut(" "+rest+" ", " "+key+sep); ok {
				v, _, _ = strings.Cut(v, " ")
				n, err := strconv.ParseInt(v, 0, 64)
				return n, err == nil
			}
		}
		return 0, false
	}
	ino, ok := value("ino")
	if !ok {
		return fmt.Errorf("an event without a file: %q", line)
	}
	theirs := f.files[uint64(ino)]
	if len(theirs) == 0 {
		return nil
	}
	from, to, begins := int64(0), int64(-1), false
	switch what {
	case "writeback_dirty_folio":
		// It names the first page only, of any number that is a power of two. The first page's own number is a multiple of
		// that, so it says how many there can be at most.
		if index, ok := value("index"); ok {
			pages := int64(1) << min(9, bits.TrailingZeros64(uint64(index)))
			from, to = index*4096, (index+pages)*4096
		}
	case "iomap_dio_complete": // the offset is the end by now
		at, ok := value("offset")
		n, told := value("ret")
		if ok && told && n >= 0 {
			from, to = max(0, at-n), at+n
		}
	default:
		at, ok := value("offset")
		n, told := value("len")
		if what == "iomap_dio_rw_begin" {
			n, told = value("length")
		} else if what != "ext4_truncate_enter" { // which comes when the file is short already
			begins = true
		}
		if ok && told && what != "ext4_collapse_range" && what != "ext4_insert_range" {
			from, to = at, at+n
		}
	}
	for _, w := range theirs {
		w.note(from, to)
		if begins {
			// The kernel says that it begins to change this, and never that it has. On a busy disk a shift took effect 300 ms after
			// it was announced, and what this pass read until then was old. So the next one reads it once more.
			if w.again == nil {
				w.again = &written{blocks: map[int64]bool{}}
			}
			w.again.note(from, to)
		}
	}
	return nil
}

// note remembers this part of the file, or all of it if that ends before it begins.
func (w *written) note(from, to int64) {
	if to < from {
		w.all = true
	}
	for b := from / block; b*block < to; b++ {
		w.blocks[b] = true
	}
}

// clean writes all that is dirty in a file to its disk, and waits. It goes in steps, so that others get their turn.
func clean(fd int, pace func(int)) error {
	// Its size is the one of now. If it has grown since the pass looked at it, what is new may be dirty as well.
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	const step = 8 << 20
	for at := int64(0); at < st.Size; at += step {
		var now unix.Cachestat_t
		err := unix.Cachestat(uint(fd), &unix.CachestatRange{Off: uint64(at), Len: step}, &now, 0)
		if err == nil && now.Dirty == 0 && now.Writeback == 0 {
			continue
		}
		if err := unix.SyncFileRange(fd, at, step, unix.SYNC_FILE_RANGE_WAIT_BEFORE|unix.SYNC_FILE_RANGE_WRITE|unix.SYNC_FILE_RANGE_WAIT_AFTER); err != nil {
			return err
		}
		if pace != nil {
			pace(int(now.Dirty) * 4096)
		}
	}
	return nil
}

// followable says whether all that can change this file is among the events, and when it was made.
func followable(fd int) (born int64, ok bool) {
	var fs unix.Statfs_t
	var st unix.Statx_t
	if unix.Fstatfs(fd, &fs) != nil || fs.Type != unix.EXT4_SUPER_MAGIC || unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BTIME, &st) != nil {
		return 0, false
	}
	return st.Btime.Sec*1e9 + int64(st.Btime.Nsec), st.Mask&unix.STATX_BTIME != 0 && st.Attributes&unix.STATX_ATTR_DAX == 0
}
