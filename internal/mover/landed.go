package mover

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/mirror"
)

// landed waits for what the disk still does for a container that stands still. A program can hand reads and writes to the kernel
// and go on (Linux native AIO, as MySQL does with files that it opens past the page cache). To stop the program does not stop
// them. A write that lands later would be missing in the copy of the file. A read is worse: the disk writes into the program's
// memory, and no page table hears of it, so the page would never be sent again. And the kernel notes that they are done in the
// memory that it shares with the program. A copy would wait for ever for what was not noted yet.
func (m *move) landed(ctx context.Context) error {
	rings, err := m.rings()
	if err != nil || len(rings) == 0 {
		return err
	}
	ctx, cancel := context.WithTimeoutCause(ctx, m.HeldAtMost, fmt.Errorf("the disk has not finished in %s what the container asked it for", m.HeldAtMost))
	defer cancel()
	files, synced, seen := []int{}, false, map[int]bool{}
	defer func() {
		for _, fd := range files {
			unix.Close(fd)
		}
	}()
	for _, r := range rings {
		if seen[r.pid] {
			continue
		}
		seen[r.pid] = true
		some, sync, err := m.c.direct(r.pid)
		files, synced = append(files, some...), synced || sync
		if err != nil {
			return err
		}
	}
	for rest := 100 * time.Microsecond; len(files) > 0; rest = min(2*rest, 2*time.Millisecond) {
		if busy, err := m.disk.Busy(files); err != nil {
			return err
		} else if busy == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(rest):
		}
	}
	quiet := 2 * time.Millisecond
	if synced { // then the kernel makes sure that the disk has kept it, between the end of the write and the note
		for _, fd := range files {
			unix.Fdatasync(fd)
		}
		quiet = 20 * time.Millisecond
	}
	// The note comes right after the end, but not in the same moment.
	for last, since := "", time.Now(); time.Since(since) < quiet; time.Sleep(200 * time.Microsecond) {
		now := ""
		for _, r := range rings {
			tail, err := r.tail()
			if err != nil {
				return err
			}
			now += strconv.Itoa(int(tail)) + " "
		}
		if now != last {
			last, since = now, time.Now()
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
	}
	return nil
}

// rings finds out by what the container asks the kernel for something without waiting for it. What it asks its disks for has an end,
// and landed waits for that. But a program can wait for its connections in the same way, for ever. A copy would think that it still
// waits, and hear of nobody. Such a container cannot move.
func (m *move) rings() ([]ring, error) {
	if n, err := os.ReadFile("/proc/sys/fs/aio-nr"); err == nil && string(bytes.TrimSpace(n)) == "0" {
		return nil, nil // nobody on this host does that
	}
	rings, err := m.c.rings()
	if err != nil || len(rings) == 0 {
		return nil, err
	}
	if m.disk == nil {
		if m.disk, err = mirror.AskDisk(m.c.table()); err != nil {
			return nil, fmt.Errorf("it uses its disks or connections without waiting for them (Linux native AIO), and this kernel does not tell when they are done: %w", err)
		}
	}
	for _, r := range rings {
		if waits, err := m.disk.Waits(r.pid, r.at); errors.Is(err, fs.ErrNotExist) {
			continue // it runs, and has just given that up
		} else if err != nil {
			return nil, fmt.Errorf("process %d uses its disks or connections without waiting for them (Linux native AIO), and what it waits for could not be found out: %w", r.pid, err)
		} else if waits {
			return nil, fmt.Errorf("%s cannot move: process %d waits for its connections by Linux native AIO (IOCB_CMD_POLL), and the machine's kernel would not know of that", m.c.Name, r.pid)
		}
	}
	return rings, nil
}

// ring is where the kernel notes for a process which of its requests are done.
type ring struct {
	pid  int
	at   string // from where to where in its memory, as /proc writes it
	from int64
}

func (r ring) tail() (uint32, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/mem", r.pid))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	head := make([]byte, 16) // id, size, head, tail
	if _, err := f.ReadAt(head, r.from); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(head[12:]), nil
}

func (c *container) rings() ([]ring, error) {
	pids, err := c.processes()
	if err != nil {
		return nil, err
	}
	var found []ring
	for _, pid := range pids {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
			continue
		} else if err != nil {
			return nil, err
		}
		for line := range bytes.Lines(raw) {
			if !bytes.Contains(line, []byte(" /[aio]")) {
				continue
			}
			at, _, _ := strings.Cut(string(line), " ")
			from, _, _ := strings.Cut(at, "-")
			n, err := strconv.ParseInt(from, 16, 64)
			if err != nil {
				return nil, err
			}
			found = append(found, ring{pid, at, n})
		}
	}
	return found, nil
}

// direct opens the files that a process reads and writes past the page cache, as the file system knows them that holds them. synced
// says that one of them is only written when the disk has kept it.
func (c *container) direct(pid int) (files []int, synced bool, err error) {
	process, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	defer unix.Close(process)
	at := fmt.Sprintf("/proc/%d/", pid)
	list, err := os.ReadDir(at + "fd")
	if err != nil {
		return nil, false, err
	}
	for _, d := range list {
		path, err := os.Readlink(at + "fd/" + d.Name())
		if err != nil || !strings.HasPrefix(path, "/") {
			continue
		}
		info, err := os.ReadFile(at + "fdinfo/" + d.Name())
		if err != nil {
			continue
		}
		_, after, _ := strings.Cut(string(info), "flags:")
		first, _, _ := strings.Cut(after, "\n")
		flags, err := strconv.ParseUint(strings.TrimSpace(first), 8, 64)
		if err != nil {
			return files, synced, fmt.Errorf("%s: %q", path, info)
		}
		if flags&unix.O_DIRECT == 0 {
			continue
		}
		synced = synced || flags&unix.O_DSYNC != 0
		number, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		fd, err := unix.PidfdGetfd(process, number, 0)
		if err != nil {
			return files, synced, fmt.Errorf("%s: %w", path, err)
		}
		var on unix.Statfs_t
		if err := unix.Fstatfs(fd, &on); err != nil || on.Type != unix.OVERLAYFS_SUPER_MAGIC {
			files = append(files, fd)
			continue
		}
		unix.Close(fd) // the container's own layer lies over others, and only the file below is asked for anything
		if fd, err = c.below(path); err != nil {
			return files, synced, err
		}
		files = append(files, fd)
	}
	return files, synced, nil
}

// below opens a file of the container's own file system in the layer that has it.
func (c *container) below(path string) (int, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", c.PID))
	if err != nil {
		return -1, err
	}
	for line := range strings.Lines(string(raw)) {
		where, what, _ := strings.Cut(strings.TrimSpace(line), " - ")
		f, g := strings.Fields(where), strings.Fields(what)
		if len(f) < 5 || f[4] != "/" || len(g) < 3 || g[0] != "overlay" {
			continue
		}
		var upper, lower []string
		for option := range strings.SplitSeq(g[2], ",") {
			name, value, _ := strings.Cut(option, "=")
			switch name {
			case "upperdir":
				upper = []string{value}
			case "lowerdir", "lowerdir+":
				lower = append(lower, strings.Split(value, ":")...)
			}
		}
		for _, dir := range append(upper, lower...) {
			if fd, err := unix.Open(filepath.Join(dir, path), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0); err == nil {
				return fd, nil
			}
		}
	}
	return -1, fmt.Errorf("it reads and writes %s past the page cache without waiting for it, and in which layer of its image that is was not found. In a volume it could be told when that is done", path)
}
