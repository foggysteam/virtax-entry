package mirror

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// Disk knows whether reads and writes that go past the page cache are still under way in a file. A program can hand them to the
// kernel and not wait for them (Linux native AIO, as MySQL uses it). They go on when the program is stopped: the disk writes into
// the file, or into the program's memory. Nothing in /proc tells of them. But the kernel counts them in the file's inode, so that
// it does not cut the file short meanwhile, and its tracing can read that number out when a file is shown to it.
//
// Through the same interface a program can wait for its connections (IOCB_CMD_POLL, as ScyllaDB and Redpanda do). The kernel has a list of what
// is waited for like that, and Disk knows whether it is empty.
type Disk struct {
	at   string // its directory in tracefs
	pipe *os.File
	base uint64
	ring string // the event that shows a ring
	list uint64 // where its list is
}

const (
	probes = "/sys/kernel/tracing/kprobe_events"
	group  = "transplant"
	most   = 256 // files to ask for at once. The answers have to fit into the kernel's buffer
	show   = 0x74706c74
)

// disks is what everything has in its name that a Disk makes in the kernel.
func disks(name string) (disk, ring, at string) {
	return "disk_" + name, "ring_" + name, filepath.Join(tracing, name+"_disk")
}

// AskDisk begins. The name is what Unfollow needs to end it if this program cannot.
func AskDisk(name string) (*Disk, error) {
	raw, err := os.ReadFile("/sys/kernel/btf/vmlinux")
	if err != nil {
		return nil, err
	}
	of, err := whereIn(raw, "file.f_inode", "inode.i_dio_count", "path.dentry", "dentry.d_inode", "inode.i_mapping", "address_space.i_private_data|private_data", "kioctx.active_reqs")
	if err != nil {
		return nil, err
	}
	disk, ring, at := disks(name)
	forgetDisk(name)
	// Each ioctl passes here with its file. The one below is known to no file system, so it does nothing else.
	err = toProbes(fmt.Sprintf("p:%s/%s security_file_ioctl busy=+%d(+%d($arg1)):s32 which=$arg3:u64 what=$arg2:u32", group, disk, of[1], of[0]))
	if err == nil {
		// Each question for a file's times and size passes here. The file of a ring leads to all that the kernel has about it.
		context := fmt.Sprintf("+%d(+%d(+%d(+%d($arg1))))", of[5], of[4], of[3], of[2])
		err = toProbes(fmt.Sprintf("p:%s/%s security_inode_getattr first=+%d(%s):u64 ring=%s:u64", group, ring, of[6], context, context))
	}
	if err == nil {
		err = os.Mkdir(at, 0o700)
	}
	d := &Disk{at: at, base: rand.Uint64() &^ 0xffff >> 1, ring: filepath.Join(at, "events", group, ring), list: uint64(of[6])}
	for _, set := range [][2]string{{"buffer_size_kb", "128"}, {"events/" + group + "/" + disk + "/filter", fmt.Sprintf("what == %d", show)}, {"events/" + group + "/" + disk + "/enable", "1"}} {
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
	disk, ring, at := disks(name)
	os.Remove(at) // which ends the events in it
	toProbes("-:" + group + "/" + disk)
	toProbes("-:" + group + "/" + ring)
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
	told := map[uint64]bool{}
	err = d.lines(func(line string) {
		which, is, ok := shown(line)
		if ok && which >= d.base && which < d.base+uint64(len(files)) && !told[which] {
			told[which] = true
			busy += is
		}
	})
	if err != nil {
		return 0, err
	}
	if len(told) != len(files) {
		return 0, fmt.Errorf("of %d files the kernel told about %d only", len(files), len(told))
	}
	return busy, nil
}

// lines gives what the kernel has told since the last time.
func (d *Disk) lines(each func(string)) error {
	for buf := make([]byte, 64<<10); ; {
		n, err := unix.Read(int(d.pipe.Fd()), buf)
		if err == unix.EINTR {
			continue
		} else if err == unix.EAGAIN || err == nil && n == 0 {
			return nil
		} else if err != nil {
			return err
		}
		for line := range strings.Lines(string(buf[:n])) {
			each(line)
		}
	}
}

// Waits says whether something is waited for through a ring that a process has at this address. It takes no time, so a program that
// runs, and does wait like that, can be met when it does not for a moment.
func (d *Disk) Waits(pid int, at string) (yes bool, err error) {
	// The ring is a file that has no name, and cannot be opened, but it can be looked at.
	fd, err := unix.Open(fmt.Sprintf("/proc/%d/map_files/%s", pid, at), unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	runtime.LockOSThread() // so that the kernel tells of this question only
	defer runtime.UnlockOSThread()
	if err = os.WriteFile(d.ring+"/filter", fmt.Appendf(nil, "common_pid == %d", unix.Gettid()), 0); err == nil {
		err = os.WriteFile(d.ring+"/enable", []byte("1"), 0)
	}
	if err != nil {
		return false, err
	}
	var st unix.Stat_t
	err = errors.Join(unix.Fstat(fd, &st), os.WriteFile(d.ring+"/enable", []byte("0"), 0))
	told := false
	return yes, errors.Join(err, d.lines(func(line string) {
		var first, ring uint64
		if i := strings.LastIndex(line, " first="); i >= 0 {
			if _, err := fmt.Sscanf(line[i:], " first=%d ring=%d", &first, &ring); err == nil && ring != 0 {
				told, yes = true, first != ring+d.list // an empty list leads to itself
			}
		}
	}), func() error {
		if !told {
			return errors.New("the kernel told nothing about a ring")
		}
		return nil
	}())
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

// whereIn finds out where in the kernel's structures some of their parts are, from its own description of its types. A part is
// asked for as struct.part, or struct.part|part if its name has changed.
func whereIn(raw []byte, parts ...string) ([]int, error) {
	bad := errors.New("this kernel's description of its types is not understood")
	to := binary.LittleEndian
	if len(raw) < 24 || to.Uint16(raw) != 0xeb9f {
		return nil, bad
	}
	head, typesAt, typesLen, textAt, textLen := int(to.Uint32(raw[4:])), int(to.Uint32(raw[8:])), int(to.Uint32(raw[12:])), int(to.Uint32(raw[16:])), int(to.Uint32(raw[20:]))
	if head+typesAt+typesLen > len(raw) || head+textAt+textLen > len(raw) {
		return nil, bad
	}
	types, text := raw[head+typesAt:head+typesAt+typesLen], raw[head+textAt:head+textAt+textLen]
	named := func(at uint32) []byte {
		name, _, _ := bytes.Cut(text[min(int(at), len(text)):], []byte{0})
		return name
	}
	type group struct {
		members []byte
		fields  bool // some of them are only bits
	}
	groups, structs := map[uint32]group{}, map[string]uint32{}
	for id := uint32(1); len(types) >= 12; id++ {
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
			return nil, bad
		}
		if kind == 4 || kind == 5 {
			groups[id] = group{types[:more], info>>31 != 0}
			if text := string(named(name)); kind == 4 && text != "" && structs[text] == 0 {
				structs[text] = id
			}
		}
		types = types[more:]
	}
	var find func(id uint32, part string, depth int) (int, bool)
	find = func(id uint32, part string, depth int) (int, bool) {
		g := groups[id]
		for m := g.members; len(m) > 0 && depth < 8; m = m[12:] {
			at := int(to.Uint32(m[8:]))
			if g.fields {
				at &= 0xffffff // above that is the width of a bit field
			}
			if name := named(to.Uint32(m)); string(name) == part {
				return at / 8, true
			} else if len(name) == 0 { // its parts count as those of the struct around it
				if inside, ok := find(to.Uint32(m[4:]), part, depth+1); ok {
					return at/8 + inside, true
				}
			}
		}
		return 0, false
	}
	var found []int
	for _, p := range parts {
		in, names, _ := strings.Cut(p, ".")
		at, ok := 0, false
		for name := range strings.SplitSeq(names, "|") {
			if !ok {
				at, ok = find(structs[in], name, 0)
			}
		}
		if !ok {
			return nil, fmt.Errorf("%w: it has no %s", bad, p)
		}
		found = append(found, at)
	}
	return found, nil
}
