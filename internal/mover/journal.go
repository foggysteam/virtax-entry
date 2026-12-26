package mover

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const journals = "/var/lib/transplant"

// journal is what somebody else needs to finish or undo a move whose mover is gone. It says what may have to be undone, not
// who owns the connection: that is asked of the gate.
type journal struct {
	Container container
	Boot      string // a restart of this host ends the original, whatever the move was doing
	Step      string
	Machine   machine
}

func (c *container) dir() string { return filepath.Join(journals, c.short()) }

func bootID() string {
	raw, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(raw))
}

// write puts the journal on the disk before it returns.
func (j *journal) write() error {
	raw, err := json.MarshalIndent(j, "", " ")
	if err != nil {
		return err
	}
	path := filepath.Join(j.Container.dir(), "journal.json")
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func readJournal(dir string) (*journal, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "journal.json"))
	if err != nil {
		return nil, err
	}
	var j journal
	return &j, json.Unmarshal(raw, &j)
}

// lock keeps two movers from working on one container. Every program this one starts holds it too, because the descriptor
// is left open for them. So when recovery gets the lock, not one part of the killed move is still running: no CRIU in the
// middle of a dump, no nft with the commit in its hands.
func lock(dir string, wait time.Duration) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "lock")
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for end := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return os.NewFile(uintptr(fd), path), nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(end) {
			unix.Close(fd)
			return nil, fmt.Errorf("another transplant works on this container (%s): %w", path, err)
		}
	}
}

// holders are the processes that have the lock file open.
func holders(dir string) []int {
	var pids []int
	paths, _ := filepath.Glob("/proc/[0-9]*/fd/*")
	for _, p := range paths {
		if to, err := os.Readlink(p); err == nil && to == filepath.Join(dir, "lock") {
			var pid int
			fmt.Sscanf(p, "/proc/%d/", &pid)
			if pid != os.Getpid() && (len(pids) == 0 || pids[len(pids)-1] != pid) {
				pids = append(pids, pid)
			}
		}
	}
	return pids
}
