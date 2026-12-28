package mover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/mirror"
)

// landed waits for what the kernel still does for a container that stands still. A program can hand reads and writes to the kernel
// and go on (Linux native AIO, as MySQL does with files that it opens past the page cache). To stop the program does not stop
// them. A write that lands later would be missing in the copy of the file. A read is worse: the disk writes into the program's
// memory, and no page table hears of it, so the page would never be sent again. And the kernel notes that they are done in the
// memory that it shares with the program. A copy would wait for ever for what was not noted yet.
func (m *move) landed(ctx context.Context, most time.Duration) error {
	rings, err := m.rings()
	if err != nil || len(rings) == 0 {
		return err
	}
	ctx, cancel := context.WithTimeoutCause(ctx, most, fmt.Errorf("the disk has not finished in %s what the container asked it for", most))
	defer cancel()
	for rest := 100 * time.Microsecond; ; rest = min(2*rest, 2*time.Millisecond) {
		if busy, err := m.disk.Busy(rings); err != nil || busy == 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(rest):
		}
	}
}

// rings finds out by what the container asks the kernel for something without waiting for it. What it asks its disks for has an end,
// and landed waits for that. But a program can wait for its connections in the same way, for ever. A copy would think that it still
// waits, and hear of nobody. Such a container cannot move.
func (m *move) rings() (rings []mirror.Ring, err error) {
	if n, err := os.ReadFile("/proc/sys/fs/aio-nr"); err == nil && string(bytes.TrimSpace(n)) == "0" {
		return nil, nil // nobody on this host does that
	}
	pids, err := m.c.processes()
	if err != nil {
		return nil, err
	}
	for _, pid := range pids {
		at, err := ringsOf(pid)
		if err != nil {
			return nil, err
		}
		for _, at := range at {
			if m.disk == nil {
				if m.disk, err = mirror.AskDisk(m.c.table()); err != nil {
					return nil, fmt.Errorf("it uses its disks or connections without waiting for them (Linux native AIO), and this kernel does not tell when they are done: %w", err)
				}
			}
			r, err := m.disk.Ring(pid, at)
			if errors.Is(err, fs.ErrNotExist) {
				continue // it runs, and has just given that up
			} else if err != nil {
				return nil, fmt.Errorf("process %d uses its disks or connections without waiting for them (Linux native AIO), and what it waits for could not be found out: %w", pid, err)
			} else if r.Waits {
				return nil, fmt.Errorf("%s cannot move: process %d waits for its connections by Linux native AIO (IOCB_CMD_POLL), and the machine's kernel would not know of that", m.c.Name, pid)
			}
			rings = append(rings, r)
		}
	}
	return rings, nil
}

// ringsOf says from where to where in its memory a process has such rings, as /proc writes it.
func ringsOf(pid int) (at []string, err error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(raw)) {
		if strings.Contains(line, " /[aio]") {
			from, _, _ := strings.Cut(line, " ")
			at = append(at, from)
		}
	}
	return at, nil
}
