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
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Disk knows whether the kernel still has something to do for a program that has stopped. A program can hand reads and writes to the
// kernel and not wait for them (Linux native AIO, as MySQL uses it for files that it opens past the page cache). They go on when the
// program is stopped: the disk writes into the file, or into the program's memory. Nothing in /proc tells of them. But the kernel has
// a counter for each ring, in which it notes for the program what is done. A request holds that counter from its beginning until all
// is over: the file is written, the program's memory too, and the note is made. The kernel's tracing can read it.
//
// Through the same interface a program can wait for its connections (IOCB_CMD_POLL, as ScyllaDB and Redpanda do). The kernel has a list of what
// is waited for like that, and Disk knows whether it is empty.
type Disk struct {
	at, name string // its directory in tracefs, and what the names of its events end with
	pipe     *os.File
	null     *os.File
	next     uint64              // the number of the next question
	list     uint64              // where a ring has its list
	cpus     []uint64            // where each processor has its own part of the kernel's memory
	counters map[uint64][]uint64 // the questions that read a counter
}

// Ring is what the kernel has about the requests of a program. Two processes that share their memory share it as well.
type Ring struct {
	Counter uint64 // or 0, if nothing can be under way there any more
	Waits   bool   // for connections
}

const (
	probes = "/sys/kernel/tracing/kprobe_events"
	group  = "transplant"
	show   = 0x74706c74
	parts  = 60 // of an answer. The kernel takes 128, but the line that asks for them must not be longer than 4096
)

func diskAt(name string) string { return filepath.Join(tracing, name+"_disk") }

// AskDisk begins. The name is what Unfollow needs to end it if this program cannot.
func AskDisk(name string) (*Disk, error) {
	raw, err := os.ReadFile("/sys/kernel/btf/vmlinux")
	if err != nil {
		return nil, err
	}
	of, err := whereIn(raw, "path.dentry", "dentry.d_inode", "inode.i_mapping", "address_space.i_private_data|private_data", "kioctx.active_reqs", "kioctx.reqs", "percpu_ref.percpu_count_ptr")
	if err != nil {
		return nil, err
	}
	possible, err := os.ReadFile("/sys/devices/system/cpu/possible")
	if err != nil {
		return nil, err
	}
	cpus, err := numbers(strings.TrimSpace(string(possible)))
	if err != nil {
		return nil, err
	}
	forgetDisk(name)
	d := &Disk{at: diskAt(name), name: name, next: rand.Uint64() &^ 0xffff >> 1, list: uint64(of[4]), counters: map[uint64][]uint64{}}
	if err := d.open(of, cpus); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *Disk) open(of []int, cpus []int) error {
	// Each question for a file's times and size passes here. The file of a ring leads to all that the kernel has about it.
	context := fmt.Sprintf("+%d(+%d(+%d(+%d($arg1))))", of[3], of[2], of[1], of[0])
	if err := toProbes(fmt.Sprintf("p:%s/ring_%s security_inode_getattr first=+%d(%s):u64 ring=%s:u64 counter=+%d(%s):u64", group, d.name, of[4], context, context, of[5]+of[6], context)); err != nil {
		return err
	}
	if err := os.Mkdir(d.at, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(d.at, "buffer_size_kb"), []byte("128"), 0); err != nil {
		return err
	}
	fd, err := unix.Open(filepath.Join(d.at, "trace_pipe"), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	d.pipe = os.NewFile(uintptr(fd), "trace_pipe")
	if d.null, err = os.Open(os.DevNull); err != nil {
		return err
	}
	var where []string
	for _, cpu := range cpus {
		where = append(where, fmt.Sprintf("@__per_cpu_offset+%d", 8*cpu))
	}
	questions, err := d.question(where)
	if err == nil {
		d.cpus, err = d.ask(questions)
	}
	return err
}

func (d *Disk) Close() {
	if d.pipe != nil {
		d.pipe.Close()
	}
	if d.null != nil {
		d.null.Close()
	}
	forgetDisk(d.name)
}

func forgetDisk(name string) {
	os.Remove(diskAt(name)) // which ends the events in it
	raw, _ := os.ReadFile(probes)
	for _, event := range eventsOf(string(raw), name) {
		toProbes("-:" + event)
	}
}

// eventsOf finds in the list of what the kernel's tracing listens to what a Disk of this name has added.
func eventsOf(list, name string) (events []string) {
	for line := range strings.Lines(list) {
		event, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		if _, event, ok := strings.Cut(event, ":"); ok && strings.HasPrefix(event, group+"/") && strings.HasSuffix(event, "_"+name) {
			events = append(events, event)
		}
	}
	return events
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

// question prepares to read some places in the kernel's memory. The numbers that it gives are what ask needs.
func (d *Disk) question(places []string) (questions []uint64, err error) {
	for some := range slices.Chunk(places, parts) {
		q := d.next
		d.next++
		// Each ioctl passes here, with its number and its argument.
		event := fmt.Sprintf("at_%x_%s", q&0xffff, d.name)
		line := fmt.Sprintf("p:%s/%s security_file_ioctl what=$arg2:u32 which=$arg3:u64", group, event)
		for i, place := range some {
			line += fmt.Sprintf(" v%d=%s:u64", i, place)
		}
		if err := toProbes(line); err != nil {
			return nil, err
		}
		at := filepath.Join(d.at, "events", group, event)
		if err := os.WriteFile(at+"/filter", fmt.Appendf(nil, "what == %d && which == %d", show, q), 0); err != nil {
			return nil, err
		}
		if err := os.WriteFile(at+"/enable", []byte("1"), 0); err != nil {
			return nil, err
		}
		questions = append(questions, q)
	}
	return questions, nil
}

// ask gives what is in those places now.
func (d *Disk) ask(questions []uint64) (values []uint64, err error) {
	for _, q := range questions {
		// No file knows this ioctl, so it does nothing but to pass where the kernel's tracing listens.
		if _, _, e := unix.Syscall(unix.SYS_IOCTL, d.null.Fd(), show, uintptr(q)); e != unix.ENOTTY && e != unix.EINVAL && e != 0 {
			return nil, e
		}
	}
	told := map[uint64][]uint64{}
	if err := d.lines(func(line string) {
		if q, values, ok := shown(line); ok {
			told[q] = values
		}
	}); err != nil {
		return nil, err
	}
	for _, q := range questions {
		if len(told[q]) == 0 {
			return nil, errors.New("the kernel's tracing did not answer")
		}
		values = append(values, told[q]...)
	}
	return values, nil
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

// Ring finds the ring that a process has at this address. It takes no time, so a program that runs, and does wait for its connections
// like that, can be met when it does not for a moment.
func (d *Disk) Ring(pid int, at string) (r Ring, err error) {
	// The ring is a file that has no name, and cannot be opened, but it can be looked at.
	fd, err := unix.Open(fmt.Sprintf("/proc/%d/map_files/%s", pid, at), unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return r, err
	}
	defer unix.Close(fd)
	runtime.LockOSThread() // so that the kernel tells of this question only
	defer runtime.UnlockOSThread()
	event := filepath.Join(d.at, "events", group, "ring_"+d.name)
	if err = os.WriteFile(event+"/filter", fmt.Appendf(nil, "common_pid == %d", unix.Gettid()), 0); err == nil {
		err = os.WriteFile(event+"/enable", []byte("1"), 0)
	}
	if err != nil {
		return r, err
	}
	var st unix.Stat_t
	err = errors.Join(unix.Fstat(fd, &st), os.WriteFile(event+"/enable", []byte("0"), 0))
	told := false
	err = errors.Join(err, d.lines(func(line string) {
		var first, ring, counter uint64
		if i := strings.LastIndex(line, " first="); i >= 0 {
			if _, err := fmt.Sscanf(line[i:], " first=%d ring=%d counter=%d", &first, &ring, &counter); err == nil {
				told = true
				// The program that made the ring may be gone, and one that it had forked still shows its pages. And a counter whose
				// lowest bits are set is about to go: who gives a ring up waits until all is done, and cannot be stopped before.
				if ring != 0 && counter&3 == 0 {
					r = Ring{Counter: counter, Waits: first != ring+d.list} // an empty list leads to itself
				}
			}
		}
	}))
	if err == nil && !told {
		err = errors.New("the kernel told nothing about a ring")
	}
	if err != nil || r.Counter == 0 || d.counters[r.Counter] != nil {
		return r, err
	}
	// Each processor counts for itself, and what one has begun another may end. Only the sum says something.
	var where []string
	for _, cpu := range d.cpus {
		where = append(where, fmt.Sprintf("@0x%x", cpu+r.Counter))
	}
	d.counters[r.Counter], err = d.question(where)
	return r, err
}

// Busy says how many requests of these rings are not over. If their programs stand still there can only be fewer of them later on. So
// it does not matter that the processors are not asked at the same moment, and if there are none, there will be none.
func (d *Disk) Busy(rings []Ring) (busy int, err error) {
	seen := map[uint64]bool{0: true}
	for _, r := range rings {
		if seen[r.Counter] {
			continue
		}
		seen[r.Counter] = true
		values, err := d.ask(d.counters[r.Counter])
		if err != nil {
			return 0, err
		}
		sum := uint64(0)
		for _, v := range values {
			sum += v
		}
		n := int64(sum) - 1 // the ring itself holds it once
		if len(values) != len(d.cpus) || n < 0 {
			return 0, fmt.Errorf("the kernel's counter for a ring is not understood: %d", values)
		}
		busy += int(n)
	}
	return busy, nil
}

// shown understands a line such as
//
//	transplant-3344  [002] .....  971.017975: at_1f_transplant_0123: (security_file_ioctl+0x0/0x90) what=1953524852 which=77 v0=1 v1=0
func shown(line string) (question uint64, values []uint64, ok bool) {
	i := strings.LastIndex(line, " which=")
	if i < 0 {
		return 0, nil, false
	}
	for n, part := range strings.Fields(line[i:]) {
		name, value, _ := strings.Cut(part, "=")
		v, err := strconv.ParseUint(value, 10, 64)
		if err != nil || n > 0 && name != fmt.Sprint("v", n-1) {
			return 0, nil, false
		}
		if n == 0 {
			question = v
		} else {
			values = append(values, v)
		}
	}
	return question, values, len(values) > 0
}

// numbers understands a list such as 0-3,8.
func numbers(list string) (all []int, err error) {
	for part := range strings.SplitSeq(list, ",") {
		first, last, more := strings.Cut(part, "-")
		if !more {
			last = first
		}
		from, err := strconv.Atoi(first)
		to, err2 := strconv.Atoi(last)
		if err := errors.Join(err, err2); err != nil || to < from || to > 1<<16 {
			return nil, fmt.Errorf("not a list of numbers: %q", list)
		}
		for n := from; n <= to; n++ {
			all = append(all, n)
		}
	}
	return all, nil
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
