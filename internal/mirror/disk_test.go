package mirror

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

type iocb struct {
	data           uint64
	key, flags     uint32
	op             uint16
	prio           int16
	fd             uint32
	buf, n, offset uint64
	_              uint64
	_, _           uint32
}

type done struct{ data, obj, res, res2 uint64 }

// asynchronously hands a file's new content to the kernel, from its end to its beginning, and does not wait. ended says how many of the
// writes the kernel has noted as done.
func asynchronously(t *testing.T, path string, content []byte) (fd, writes int, ended func() int) {
	t.Helper()
	const piece = 128 << 10
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_DIRECT|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skip("no direct writes here: ", err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	mem, err := unix.Mmap(-1, 0, len(content), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_POPULATE)
	must(t, err)
	copy(mem, content)
	writes = len(content) / piece
	var ring uintptr
	if _, _, e := unix.Syscall(unix.SYS_IO_SETUP, uintptr(writes), uintptr(unsafe.Pointer(&ring)), 0); e != 0 {
		t.Skip("io_setup: ", e)
	}
	list := make([]*iocb, writes)
	for i := range list {
		at := (writes - 1 - i) * piece
		list[i] = &iocb{op: 1, fd: uint32(fd), buf: uint64(uintptr(unsafe.Pointer(&mem[at]))), n: piece, offset: uint64(at)}
	}
	if n, _, e := unix.Syscall(unix.SYS_IO_SUBMIT, ring, uintptr(writes), uintptr(unsafe.Pointer(&list[0]))); int(n) != writes {
		t.Skipf("io_submit took %d: %v", int(n), e)
	}
	events, n := make([]done, writes), 0
	return fd, writes, func() int {
		var now unix.Timespec
		more, _, e := unix.Syscall6(unix.SYS_IO_GETEVENTS, ring, 0, uintptr(writes), uintptr(unsafe.Pointer(&events[0])), uintptr(unsafe.Pointer(&now)), 0)
		if e != 0 {
			t.Fatal(e)
		}
		for _, x := range events[:more] {
			if x.res != piece {
				t.Fatalf("a write ended with %d", int64(x.res))
			}
		}
		n += int(more)
		return n
	}
}

// What a database does that hands its writes to the disk and goes on. Then it is stopped, and the disk is not. Whoever copies the file
// has to wait, and has to know for how long.
func TestDisk(t *testing.T) {
	const size = 64 << 20
	src, dst := t.TempDir(), t.TempDir()
	path := filepath.Join(src, "ibdata1")
	must(t, os.WriteFile(path, bytes.Repeat([]byte("old page"), size/8), 0o600))
	d, err := AskDisk("test")
	if err != nil {
		if os.Getenv("GITHUB_ACTIONS") != "" && os.Getuid() == 0 {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	defer d.Close()
	s := from(t, src)
	send(t, s, dst, nil)
	fd, most := 0, 0
	for try := 0; most == 0; try++ { // or the disk was done before the first question
		if try == 20 {
			t.Fatal("the disk is too fast here, so this shows nothing")
		}
		var writes int
		var ended func() int
		fd, writes, ended = asynchronously(t, path, bytes.Repeat(fmt.Appendf(nil, "page %02d ", try), size/8))
		began := time.Now()
		for {
			n, err := d.Busy([]int{fd})
			must(t, err)
			if most = max(most, n); n == 0 {
				break
			}
		}
		took := time.Since(began)
		time.Sleep(2 * time.Millisecond) // the kernel notes it right after
		if n := ended(); n != writes {
			t.Errorf("nothing is under way any more, and %d of %d writes have ended", n, writes)
		}
		t.Logf("%d of %d writes were under way, for %v", most, writes, took)
	}
	s.Still = true
	send(t, s, dst, nil)
	same(t, src, dst)

	many := make([]int, 3*256+7) // more than are asked for at once
	for i := range many {
		many[i] = fd
	}
	if n, err := d.Busy(many); err != nil || n != 0 {
		t.Errorf("%d, %v", n, err)
	}
	d.Close()
	if raw, err := os.ReadFile(probes); err != nil || strings.Contains(string(raw), "disk_test") {
		t.Errorf("something is left in the kernel: %s %v", raw, err)
	}
}

func TestShown(t *testing.T) {
	for line, want := range map[string][2]int{
		" transplant-3344  [002] .....  971.017975: disk_x: (security_file_ioctl+0x0/0x90) busy=3 which=77 what=1953524852\n":                  {77, 3},
		" busy=9 which=9-12  [002] d.h1.  971.017975: disk_x: (security_file_ioctl+0x0/0x90) busy=0 which=18446744073709551 what=1953524852\n": {18446744073709551, 0},
		"CPU:1 [LOST 12 EVENTS]\n": {-1, -1},
	} {
		which, busy, ok := shown(line)
		if ok != (want[0] >= 0) || ok && (which != uint64(want[0]) || busy != want[1]) {
			t.Errorf("%q: %d %d %v", line, which, busy, ok)
		}
	}
}

func TestWhereIn(t *testing.T) {
	// The smallest description that has what is looked for: a number, another struct file, the right one, an inode with bit fields, and
	// a struct with a part of a struct that has no name.
	text := "\x00int\x00file\x00f_inode\x00inode\x00i_dio_count\x00other\x00kioctx\x00active_reqs\x00"
	at := func(name string) uint32 { return uint32(strings.Index(text, "\x00"+name+"\x00") + 1) }
	var types []uint32
	types = append(types, at("int"), 1<<24, 4, 32)
	types = append(types, at("file"), 4<<24|2, 48, at("other"), 1, 0, at("f_inode"), 1, 40*8)
	types = append(types, at("inode"), 1<<31|4<<24|2, 400, at("other"), 1, 3<<24|7, at("i_dio_count"), 1, 344*8)
	types = append(types, 0, 4<<24|2, 24, at("other"), 1, 0, at("active_reqs"), 1, 8*8)
	types = append(types, at("kioctx"), 4<<24|2, 400, at("other"), 1, 0, 0, 4, 128*8)
	raw := binary.LittleEndian.AppendUint32(nil, 0x0001eb9f)
	for _, n := range append([]uint32{24, 0, uint32(4 * len(types)), uint32(4 * len(types)), uint32(len(text))}, types...) {
		raw = binary.LittleEndian.AppendUint32(raw, n)
	}
	raw = append(raw, text...)
	if of, err := whereIn(raw, "file.f_inode", "inode.i_dio_count", "kioctx.active_reqs", "file.gone|f_inode"); err != nil || !slices.Equal(of, []int{40, 344, 136, 40}) {
		t.Errorf("%d %v", of, err)
	}
	if of, err := whereIn(raw, "file.gone"); err == nil {
		t.Errorf("found what is not there: %d", of)
	}
	for n := range len(raw) { // cut short anywhere, it may fail and may not panic
		whereIn(raw[:n], "file.f_inode", "kioctx.active_reqs")
	}
	if raw, err := os.ReadFile("/sys/kernel/btf/vmlinux"); err == nil {
		of, err := whereIn(raw, "file.f_inode", "inode.i_dio_count", "path.dentry", "dentry.d_inode", "inode.i_mapping", "address_space.i_private_data|private_data", "kioctx.active_reqs")
		if err != nil || of[6] == 0 || of[2] != 8 {
			t.Errorf("this kernel: %d %v", of, err)
		}
		t.Logf("this kernel: %d", of)
	}
}

// A program can wait for its connections through the same interface.
func TestWaits(t *testing.T) {
	d, err := AskDisk("test")
	if err != nil {
		if os.Getenv("GITHUB_ACTIONS") != "" && os.Getuid() == 0 {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	defer d.Close()
	var ring uintptr
	if _, _, e := unix.Syscall(unix.SYS_IO_SETUP, 8, uintptr(unsafe.Pointer(&ring)), 0); e != 0 {
		t.Skip("io_setup: ", e)
	}
	defer unix.Syscall(unix.SYS_IO_DESTROY, ring, 0, 0)
	maps, err := os.ReadFile("/proc/self/maps")
	must(t, err)
	at := ""
	for line := range strings.Lines(string(maps)) {
		if strings.HasPrefix(line, fmt.Sprintf("%x-", ring)) {
			at, _, _ = strings.Cut(line, " ")
		}
	}
	r, w, err := os.Pipe()
	must(t, err)
	defer r.Close()
	defer w.Close()
	is := func(want bool) {
		t.Helper()
		if yes, err := d.Waits(os.Getpid(), at); err != nil || yes != want {
			t.Errorf("waits: %v, %v", yes, err)
		}
	}
	is(false)
	one := &iocb{op: 5, fd: uint32(r.Fd()), buf: unix.POLLIN}
	list := []*iocb{one}
	if n, _, e := unix.Syscall(unix.SYS_IO_SUBMIT, ring, 1, uintptr(unsafe.Pointer(&list[0]))); n != 1 {
		t.Skip("io_submit: ", e)
	}
	is(true)
	is(true)
	w.WriteString("x")
	is(false)
}
