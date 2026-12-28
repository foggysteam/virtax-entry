package mirror

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Disk knows whether reads and writes that go past the page cache are still under way in a file. A program can hand them to the
// kernel and not wait for them (Linux native AIO, as MySQL uses it). They go on when the program is stopped: the disk writes into
// the file, or into the program's memory. Nothing in /proc tells of them. But the kernel counts them in the file's inode, so that
// it does not cut the file short meanwhile, and its tracing can read that number out when a file is shown to it.
type Disk struct {
	at   string // its directory in tracefs
	pipe *os.File
	base uint64
}

const (
	probes = "/sys/kernel/tracing/kprobe_events"
	group  = "transplant"
	most   = 256 // files to ask for at once. The answers have to fit into the kernel's buffer
	show   = 0x74706c74
)

// disks is what everything has in its name that a Disk makes in the kernel.
func disks(name string) (probe, at string) {
	return "disk_" + name, filepath.Join(tracing, name+"_disk")
}

// AskDisk begins. The name is what Unfollow needs to end it if this program cannot.
func AskDisk(name string) (*Disk, error) {
	raw, err := os.ReadFile("/sys/kernel/btf/vmlinux")
	if err != nil {
		return nil, err
	}
	inode, count, err := whereCounted(raw)
	if err != nil {
		return nil, err
	}
	probe, at := disks(name)
	forgetDisk(name)
	// Each ioctl passes here with its file. The one below is known to no file system, so it does nothing else.
	err = toProbes(fmt.Sprintf("p:%s/%s security_file_ioctl busy=+%d(+%d($arg1)):s32 which=$arg3:u64 what=$arg2:u32", group, probe, count, inode))
	if err == nil {
		err = os.Mkdir(at, 0o700)
	}
	d := &Disk{at: at, base: rand.Uint64() &^ 0xffff >> 1}
	for _, set := range [][2]string{{"buffer_size_kb", "128"}, {"events/" + group + "/" + probe + "/filter", fmt.Sprintf("what == %d", show)}, {"events/" + group + "/" + probe + "/enable", "1"}} {
		if err == nil {
			err = os.WriteFile(filepath.Join(at, set[0]), []byte(set[1]), 0)
		}
	}
	if err == nil {
		var fd int
		if fd, err = unix.Open(filepath.Join(at, "trace_pipe"), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0); err == nil {
			d.pipe = os.NewFile(uintptr(fd), "trace_pipe")
		}
	}
	if err != nil {
		forgetDisk(name)
		return nil, err
	}
	return d, nil
}

func (d *Disk) Close() {
	d.pipe.Close()
	forgetDisk(strings.TrimSuffix(filepath.Base(d.at), "_disk"))
}

func forgetDisk(name string) {
	probe, at := disks(name)
	os.Remove(at) // which ends the events in it
	toProbes("-:" + group + "/" + probe)
}

// toProbes adds a line to what the kernel's tracing listens to. To write that file anew would take everybody's away.
func toProbes(line string) error {
	f, err := os.OpenFile(probes, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(line + "\n")
	return errors.Join(err, f.Close())
}

// Busy says how many reads and writes are under way in these files, together.
func (d *Disk) Busy(files []int) (int, error) {
	busy := 0
	for len(files) > 0 {
		n := min(most, len(files))
		one, err := d.busy(files[:n])
		if err != nil {
			return 0, err
		}
		busy, files = busy+one, files[n:]
	}
	return busy, nil
}

func (d *Disk) busy(files []int) (busy int, err error) {
	d.base += most
	for i, fd := range files {
		if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), show, uintptr(d.base)+uintptr(i)); e != unix.ENOTTY && e != unix.EINVAL && e != 0 {
			return 0, fmt.Errorf("file %d: %w", i, e)
		}
	}
	told, buf := map[uint64]bool{}, make([]byte, 64<<10)
	for {
		n, err := unix.Read(int(d.pipe.Fd()), buf)
		if err == unix.EINTR {
			continue
		} else if err == unix.EAGAIN || err == nil && n == 0 {
			break
		} else if err != nil {
			return 0, err
		}
		for line := range strings.Lines(string(buf[:n])) {
			which, is, ok := shown(line)
			if ok && which >= d.base && which < d.base+uint64(len(files)) && !told[which] {
				told[which] = true
				busy += is
			}
		}
	}
	if len(told) != len(files) {
		return 0, fmt.Errorf("of %d files the kernel told about %d only", len(files), len(told))
	}
	return busy, nil
}

// shown understands a line such as
//
//	transplant-3344  [002] .....  971.017975: disk_transplant_0123: (security_file_ioctl+0x0/0x90) busy=3 which=77 what=1953524852
func shown(line string) (which uint64, busy int, ok bool) {
	i := strings.LastIndex(line, " busy=")
	if i < 0 {
		return 0, 0, false
	}
	n, err := fmt.Sscanf(line[i:], " busy=%d which=%d", &busy, &which)
	return which, busy, err == nil && n == 2
}

// whereCounted finds two places in the kernel's own description of its types: that of the inode in an open file, and that of the
// count in the inode.
func whereCounted(raw []byte) (inode, count int, err error) {
	bad := errors.New("this kernel's description of its types is not understood")
	to := binary.LittleEndian
	if len(raw) < 24 || to.Uint16(raw) != 0xeb9f {
		return 0, 0, bad
	}
	head, typesAt, typesLen, textAt, textLen := int(to.Uint32(raw[4:])), int(to.Uint32(raw[8:])), int(to.Uint32(raw[12:])), int(to.Uint32(raw[16:])), int(to.Uint32(raw[20:]))
	if head+typesAt+typesLen > len(raw) || head+textAt+textLen > len(raw) {
		return 0, 0, bad
	}
	types, text := raw[head+typesAt:head+typesAt+typesLen], raw[head+textAt:head+textAt+textLen]
	is := func(at uint32, name string) bool {
		return bytes.HasPrefix(text[min(int(at), len(text)):], []byte(name+"\x00"))
	}
	inode, count = -1, -1
	for len(types) >= 12 {
		name, info := to.Uint32(types), to.Uint32(types[4:])
		n, kind := int(info&0xffff), info>>24&31
		types = types[12:]
		more := 0 // what follows a type, by its kind
		switch kind {
		case 1, 14, 17: // a number, a variable, a tag on a declaration
			more = 4
		case 3: // an array
			more = 12
		case 4, 5, 15, 19: // a struct, a union, a section, a long enum
			more = 12 * n
		case 6, 13: // an enum, a function's arguments
			more = 8 * n
		}
		if more > len(types) {
			return 0, 0, bad
		}
		if kind == 4 {
			for m := types[:more]; len(m) > 0; m = m[12:] {
				bits := to.Uint32(m[8:])
				if info>>31 != 0 {
					bits &= 0xffffff // above that is the width of a bit field
				}
				if inode < 0 && is(name, "file") && is(to.Uint32(m), "f_inode") {
					inode = int(bits / 8)
				}
				if count < 0 && is(name, "inode") && is(to.Uint32(m), "i_dio_count") {
					count = int(bits / 8)
				}
			}
		}
		types = types[more:]
	}
	if inode < 0 || count < 0 {
		return 0, 0, fmt.Errorf("%w: f_inode %d, i_dio_count %d", bad, inode, count)
	}
	return inode, count, nil
}
