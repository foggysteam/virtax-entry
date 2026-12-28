package mirror

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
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
	const piece = 512 << 10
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
	const size = 256 << 20
	src, dst := t.TempDir(), t.TempDir()
	path := filepath.Join(src, "ibdata1")
	must(t, os.WriteFile(path, bytes.Repeat([]byte("old page"), size/8), 0o600))
	unix.Sync()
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
	fd, writes, ended := asynchronously(t, path, bytes.Repeat([]byte("new page"), size/8))
	most, began := 0, time.Now()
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
	if most == 0 {
		t.Error("the disk was done before the first question, so this shows nothing")
	}
	t.Logf("%d of %d writes were under way, for %v", most, writes, took)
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

func TestWhereCounted(t *testing.T) {
	// The smallest description that has what is looked for: a number, another struct file, the right one, and an inode with bit fields.
	text := "\x00int\x00file\x00f_inode\x00inode\x00i_dio_count\x00other\x00"
	at := func(name string) uint32 { return uint32(strings.Index(text, "\x00"+name+"\x00") + 1) }
	var types []uint32
	types = append(types, at("int"), 1<<24, 4, 32)
	types = append(types, at("file"), 4<<24|1, 8, at("other"), 1, 0)
	types = append(types, at("file"), 4<<24|2, 48, at("other"), 1, 0, at("f_inode"), 1, 40*8)
	types = append(types, at("inode"), 1<<31|4<<24|2, 400, at("other"), 1, 3<<24|7, at("i_dio_count"), 1, 344*8)
	raw := binary.LittleEndian.AppendUint32(nil, 0x0001eb9f)
	for _, n := range append([]uint32{24, 0, uint32(4 * len(types)), uint32(4 * len(types)), uint32(len(text))}, types...) {
		raw = binary.LittleEndian.AppendUint32(raw, n)
	}
	raw = append(raw, text...)
	if inode, count, err := whereCounted(raw); err != nil || inode != 40 || count != 344 {
		t.Errorf("%d %d %v", inode, count, err)
	}
	for n := range len(raw) { // cut short anywhere, it may fail and may not panic
		whereCounted(raw[:n])
	}
	if raw, err := os.ReadFile("/sys/kernel/btf/vmlinux"); err == nil {
		inode, count, err := whereCounted(raw)
		if err != nil || inode <= 0 || count <= 0 {
			t.Errorf("this kernel: %d %d %v", inode, count, err)
		}
		t.Logf("this kernel: f_inode at %d, i_dio_count at %d", inode, count)
	}
}
