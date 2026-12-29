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

func ask(t *testing.T) *Disk {
	t.Helper()
	d, err := AskDisk("test")
	if err != nil {
		if os.Getenv("GITHUB_ACTIONS") != "" && os.Getuid() == 0 {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	t.Cleanup(d.Close)
	return d
}

type aio struct {
	ring uintptr
	at   string // as /proc writes it
}

func newAIO(t *testing.T, most int) (a aio) {
	t.Helper()
	if _, _, e := unix.Syscall(unix.SYS_IO_SETUP, uintptr(most), uintptr(unsafe.Pointer(&a.ring)), 0); e != 0 {
		t.Skip("io_setup: ", e)
	}
	t.Cleanup(func() { unix.Syscall(unix.SYS_IO_DESTROY, a.ring, 0, 0) })
	maps, err := os.ReadFile("/proc/self/maps")
	must(t, err)
	for line := range strings.Lines(string(maps)) {
		if strings.HasPrefix(line, fmt.Sprintf("%x-", a.ring)) {
			a.at, _, _ = strings.Cut(line, " ")
		}
	}
	return a
}

func (a aio) submit(t *testing.T, list ...*iocb) {
	t.Helper()
	if n, _, e := unix.Syscall(unix.SYS_IO_SUBMIT, a.ring, uintptr(len(list)), uintptr(unsafe.Pointer(&list[0]))); int(n) != len(list) {
		t.Fatalf("io_submit took %d of %d: %v", int(n), len(list), e)
	}
}

// ended says how many more the kernel has noted as done, and does not wait.
func (a aio) ended(t *testing.T) int {
	t.Helper()
	events := make([]done, 1024)
	var now unix.Timespec
	n, e := uintptr(0), unix.EINTR
	for e == unix.EINTR { // Go interrupts its own threads
		n, _, e = unix.Syscall6(unix.SYS_IO_GETEVENTS, a.ring, 0, uintptr(len(events)), uintptr(unsafe.Pointer(&events[0])), uintptr(unsafe.Pointer(&now)), 0)
	}
	if e != 0 {
		t.Fatal(e)
	}
	for _, x := range events[:n] {
		if int64(x.res) < 0 {
			t.Fatalf("a request ended with %d", int64(x.res))
		}
	}
	return int(n)
}

// What a database does that hands its writes to the disk and goes on. Then it is stopped, and the disk is not. Whoever copies the file
// has to wait, and has to know for how long. It must not matter what kind of request it is, nor whether the file is still open.
func TestDisk(t *testing.T) {
	const size, piece, writes = 64 << 20, 128 << 10, 512
	for name, how := range map[string]struct{ flags, op, closed int }{
		"written": {unix.O_DIRECT, 1, 0},
		"written, and the file is closed meanwhile": {unix.O_DIRECT, 1, 1},
		"written to be kept":                        {unix.O_DIRECT | unix.O_DSYNC, 1, 0},
		"synced":                                    {0, 3, 0}, // IOCB_CMD_FDSYNC
	} {
		t.Run(name, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			path := filepath.Join(src, "ibdata1")
			must(t, os.WriteFile(path, bytes.Repeat([]byte("old page"), size/8), 0o600))
			d, a := ask(t), newAIO(t, writes)
			s := from(t, src)
			send(t, s, dst, nil)
			mem, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_POPULATE)
			must(t, err)
			defer unix.Munmap(mem)
			most := 0
			for try := 0; most == 0; try++ { // or the disk was done before the first question
				if try == 20 {
					t.Fatal("the disk is too fast here, so this shows nothing")
				}
				copy(mem, bytes.Repeat(fmt.Appendf(nil, "page %02d ", try), size/8))
				fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC|how.flags, 0)
				if err != nil {
					t.Skip("no direct writes here: ", err)
				}
				var list []*iocb
				if how.op == 1 {
					for at := size - piece; at >= 0; at -= piece {
						list = append(list, &iocb{op: 1, fd: uint32(fd), buf: uint64(uintptr(unsafe.Pointer(&mem[at]))), n: piece, offset: uint64(at)})
					}
				} else {
					_, err := unix.Pwrite(fd, mem, 0)
					must(t, err)
					list = []*iocb{{op: uint16(how.op), fd: uint32(fd)}}
				}
				find := func() Ring {
					r, err := d.Ring(os.Getpid(), a.at)
					must(t, err)
					if r.Waits {
						t.Fatal("it waits for no connection")
					}
					return r
				}
				r := find() // before that, because it takes some milliseconds, and a fast disk is done by then
				a.submit(t, list...)
				if how.closed == 1 {
					must(t, unix.Close(fd))
				}
				for began, noted := time.Now(), 0; ; r = find() {
					n, err := d.Busy([]Ring{r, r}) // twice the same is once
					must(t, err)
					if noted += a.ended(t); n > len(list) {
						t.Fatalf("%d of %d requests are under way", n, len(list))
					} else if n > 0 {
						most = max(most, n)
						continue
					}
					if noted != len(list) {
						t.Errorf("nothing is under way any more, and %d of %d requests have been noted", noted, len(list))
					}
					t.Logf("%d of %d were under way, for %v", most, len(list), time.Since(began))
					break
				}
				if how.closed == 0 {
					must(t, unix.Close(fd))
				}
			}
			s.Still = true
			send(t, s, dst, nil)
			same(t, src, dst)
			d.Close()
			if raw, err := os.ReadFile(probes); err != nil || len(eventsOf(string(raw), "test")) > 0 {
				t.Errorf("something is left in the kernel: %s %v", raw, err)
			}
		})
	}
}

func TestShown(t *testing.T) {
	for line, want := range map[string][]uint64{
		" transplant-3344  [002] .....  971.017975: at_1f_x: (security_task_prctl+0x0/0x90) what=1953524852 which=77 v0=3\n":                                          {77, 3},
		" which=9 v0=1-12  [002] d.h1.  971.017975: at_1f_x: (security_task_prctl+0x0/0x90) what=1953524852 which=9223372036854775807 v0=18446744073709551615 v1=0\n": {9223372036854775807, 18446744073709551615, 0},
		" transplant-3344  [002] .....  971.017975: at_1f_x: (security_task_prctl+0x0/0x90) what=1953524852 which=77 v0=(fault)\n":                                    nil,
		" transplant-3344  [002] .....  971.017975: at_1f_x: (security_task_prctl+0x0/0x90) what=1953524852 which=77 v0=1 v2=1\n":                                     nil,
		"CPU:1 [LOST 12 EVENTS]\n": nil,
	} {
		question, values, ok := shown(line)
		if ok != (want != nil) || ok && !slices.Equal(append([]uint64{question}, values...), want) {
			t.Errorf("%q: %d %d %v", line, question, values, ok)
		}
	}
}

func TestEventsOf(t *testing.T) {
	list := "p:transplant/ring_transplant_12 security_inode_getattr first=+1($arg1):u64\np:transplant/at_1f_transplant_12 security_task_prctl\n" +
		"p:transplant/at_1f_transplant_13 security_task_prctl\np:mine/ring_transplant_12 do_exit\nr4:kprobes/other vfs_read\n"
	if got := eventsOf(list, "transplant_12"); !slices.Equal(got, []string{"transplant/ring_transplant_12", "transplant/at_1f_transplant_12"}) {
		t.Errorf("%q", got)
	}
}

func TestNumbers(t *testing.T) {
	if got, err := numbers("0-3,8,10-11"); err != nil || !slices.Equal(got, []int{0, 1, 2, 3, 8, 10, 11}) {
		t.Errorf("%d %v", got, err)
	}
	for _, bad := range []string{"", "3-1", "0-", "x", "0-9999999"} {
		if got, err := numbers(bad); err == nil {
			t.Errorf("%q: %d", bad, got)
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
		of, err := whereIn(raw, "path.dentry", "dentry.d_inode", "inode.i_mapping", "address_space.i_private_data|private_data", "kioctx.active_reqs", "kioctx.reqs", "percpu_ref.percpu_count_ptr")
		if err != nil || of[0] != 8 || of[4] == 0 || of[6] != 0 {
			t.Errorf("this kernel: %d %v", of, err)
		}
		t.Logf("this kernel: %d", of)
	}
}

// A program can wait for its connections through the same interface.
func TestWaits(t *testing.T) {
	d, a := ask(t), newAIO(t, 8)
	r, w, err := os.Pipe()
	must(t, err)
	defer r.Close()
	defer w.Close()
	is := func(want bool) {
		t.Helper()
		ring, err := d.Ring(os.Getpid(), a.at)
		if err != nil || ring.Waits != want {
			t.Errorf("%+v, %v", ring, err)
		}
		if n, err := d.Busy([]Ring{ring}); err != nil || (n == 1) != want {
			t.Errorf("%d under way, %v", n, err)
		}
	}
	is(false)
	a.submit(t, &iocb{op: 5, fd: uint32(r.Fd()), buf: unix.POLLIN})
	is(true)
	is(true)
	w.WriteString("x")
	is(false)
}
