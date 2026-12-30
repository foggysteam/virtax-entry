package mover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/tcp"
	"transplant/internal/wire"
)

var journals = "/var/lib/transplant"

// journal is what somebody else needs to finish or undo a move whose mover is gone. It says what may have to be undone, not
// who owns the connection: that is asked of the gate.
type journal struct {
	Container container
	Boot      string // a restart of this host ends the original, whatever the move was doing
	Step      string
	Machine   machine
	Mover     int // the process that does the move, and when it started
	Since     string

	Back    *back            `json:",omitempty"` // it is on its way back to a point
	Asleep  *asleep          `json:",omitempty"` // its machine sleeps, or is about to
	Leaving leaving          `json:",omitempty"` // it is about to need this host no more
	Ended   []tcp.Connection `json:",omitempty"` // those by way of this host that end with that
	Rest    time.Duration    `json:",omitempty"` // it is to sleep whenever it had nothing to do for so long
	Lost    bool             `json:",omitempty"` // somebody has said that its machine will never run again
	Shut    bool             `json:",omitempty"` // its machine was told to keep out who comes straight there, and may still do it

	runs  time.Time // since when the original goes on, after undo
	ahead bool      // the disk may say "commit" already, although this move has not come that far
}

// Started says when a process started, in the kernel's words, or nothing if there is none. With the number it makes sure
// that a process is still the same one. One that was killed may be there for some time yet, while the kernel ends what it was
// doing, such as a write to a slow disk. It counts as gone.
func Started(pid int) string {
	raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	f := strings.Fields(string(raw[strings.LastIndexByte(string(raw), ')')+1:]))
	if len(f) < 20 || f[0] == "Z" {
		return ""
	}
	const exiting, kill = 4, 1 << (unix.SIGKILL - 1)
	if flags, _ := strconv.ParseUint(f[6], 10, 64); flags&exiting != 0 {
		return ""
	}
	status, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	for _, line := range strings.Split(string(status), "\n") {
		if name, value, _ := strings.Cut(line, ":"); name == "SigPnd" || name == "ShdPnd" {
			if pending, _ := strconv.ParseUint(strings.TrimSpace(value), 16, 64); pending&kill != 0 {
				return ""
			}
		}
	}
	return f[19]
}

var errUnknown = errors.New("the gate on this host is gone")

// owner says who has the connection. The gate knows. But a firewall that is loaded anew takes the gate away, and so does a
// restart of this host. Then the journal has to say it, and between its last two entries only the copy itself can. Once a move is
// done, the original never gets it back, whatever the gate looks like.
func (j *journal) owner(ctx context.Context) (owner, error) {
	who, err := j.Container.holds(ctx)
	if err != nil || who != "" && (who.left() || j.Step != "done") {
		return who, err
	}
	switch j.Step {
	case "done", "release":
		return moved, nil
	case "commit":
		// The copy says nothing before it was released, whatever became of the gate. So if it was not, nobody ever heard it.
		var s wire.Status
		if err := j.Machine.client().Call(ctx, "status", struct{}{}, &s); err != nil {
			if j.Machine.gone(ctx) { // then the original is all there is
				return original, nil
			}
			return "", fmt.Errorf("%[5]w: only the machine %[1]s at %[2]s can say whether %[3]s has moved, and it does not answer: %[4]w. If it is stopped, start it. If it will never run again: transplant recover %[3]s --original. Then %[3]s goes on with what it had when it was stopped", j.Machine.Name, j.Machine.Address, j.Container.Name, err, errUnknown)
		}
		if s.Released && s.Move == j.Machine.Mark {
			return moved, nil
		}
	}
	return original, nil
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
	return writeSafely(filepath.Join(j.Container.dir(), "journal.json"), raw)
}

// writeSafely returns when the disk has it. Whenever this host ends, the file holds the old text or the new one.
func writeSafely(path string, raw []byte) error {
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
	return listed(filepath.Dir(path))
}

// listed returns when the disk has what was added to a directory, and taken from it.
func listed(path string) error {
	dir, err := os.Open(path)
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
// middle of a dump, no nft with the commit in its hands. Without the directory there is nothing to lock.
func lock(dir string, wait time.Duration) (*holding, error) {
	path := filepath.Join(dir, "lock")
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for end := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			// Whoever had it may have removed the directory at the end. Then this lock is of a file that nobody else will find.
			var mine, now unix.Stat_t
			if unix.Fstat(fd, &mine) == nil && unix.Stat(path, &now) == nil && mine.Ino == now.Ino && mine.Dev == now.Dev {
				held := &holding{os.NewFile(uintptr(fd), path)}
				held.Truncate(0)
				held.WriteAt(fmt.Appendf(nil, "%d %s", os.Getpid(), Started(os.Getpid())), 0)
				return held, nil
			}
			unix.Close(fd)
			return lock(dir, time.Until(end))
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(end) {
			unix.Close(fd)
			return nil, fmt.Errorf("another transplant works on this container (%s): %w", path, err)
		}
	}
}

// holding is a lock that this process has.
type holding struct{ *os.File }

// Close lets go of it at once. A program that this process has started for another container meanwhile has the file open as well, and
// would keep it until it ends.
func (h *holding) Close() error {
	if h == nil {
		return os.ErrInvalid
	}
	unix.Flock(int(h.Fd()), unix.LOCK_UN)
	return h.File.Close()
}

// claim is a lock for whoever begins something new.
func claim(dir string, wait time.Duration) (held *holding, err error) {
	for range 100 { // somebody else may be about to remove it
		if err = os.MkdirAll(dir, 0o700); err != nil {
			break
		}
		if held, err = lock(dir, wait); !errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	return held, err
}

// remove takes away all that this host keeps in writing, and the lock, which is still held.
func (c *container) remove() error {
	for _, name := range []string{"journal.json", "journal.json.new", "lock"} {
		if err := os.Remove(filepath.Join(c.dir(), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// A journal that is back after a power cut would take a container for moved that this host has nothing to do with any more.
	if err := listed(c.dir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.RemoveAll(c.dir())
}

// worked says whether the one who took the lock last is still there. What it had started may hold the lock for longer.
func worked(dir string) bool {
	raw, _ := os.ReadFile(filepath.Join(dir, "lock"))
	pid, since, _ := strings.Cut(string(raw), " ")
	n, _ := strconv.Atoi(pid)
	return n > 0 && since != "" && Started(n) == since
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

// neverSpoke says that the copy is gone and that nothing of it was ever heard, although the move was committed. Then, and
// only then, the original may still go on: every packet of the copy would have come through this host. The machine has to be
// down, or to say itself that the copy does not run, so that it cannot begin to speak now.
func (j *journal) neverSpoke(ctx context.Context) bool {
	if !j.Machine.down(ctx) {
		var s wire.Status
		if err := j.Machine.client().Call(ctx, "status", struct{}{}, &s); err != nil && !j.Machine.down(ctx) || s.Running {
			return false
		}
	}
	return !j.Container.heard(ctx)
}

// down says whether virtax says that the machine has stopped, or that there is none.
func (x machine) down(ctx context.Context) bool {
	if x.ID == "" {
		return false
	}
	now, err := x.phase(ctx)
	return now == "stopped" || err != nil && x.gone(ctx)
}

// silence is after how long a virtax that has taken a question will not answer it any more. vx itself would wait for ever.
var silence = 20 * time.Second

// phase is what virtax says of the machine: running, stopped, or moving. While virtax takes one from server to server, it calls it stopped for
// a moment, and that is no reason to give it up.
func (x machine) phase(ctx context.Context) (string, error) {
	ctx, enough := context.WithTimeout(ctx, silence)
	defer enough()
	var now struct{ Phase, Moving string }
	err := vx(ctx, &now, "machine", "get", x.ID)
	if now.Moving != "" {
		now.Phase = "moving"
	}
	return now.Phase, err
}

// gone says whether virtax has no such machine any more. A question is answered by one server, out of what that one knows so far, and just
// after its start this may be little. What is to change is decided by the whole cluster, so this asks for a change that changes nothing.
func (x machine) gone(ctx context.Context) bool {
	if x.ID == "" || x.Name == "" {
		return false
	}
	ctx, enough := context.WithTimeout(ctx, silence)
	defer enough()
	const missing = 3 // how vx ends then (cli/src/failure.rs)
	var ended *exec.ExitError
	return errors.As(vx(ctx, nil, "machine", "update", x.ID, "--name", x.Name), &ended) && ended.ExitCode() == missing
}

// whileUp ends what waits for the machine's agent as soon as the machine has stopped. Without that, whoever asks it only
// learns after some seconds that nobody answers, and clients wait for as long.
func (x machine) whileUp(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
			if x.down(ctx) {
				cancel(errors.New("the machine has stopped"))
				return
			}
		}
	}()
	return ctx, func() { cancel(nil) }
}

// flush writes out what this host still holds back for the disk. Later, while the container stands still, Docker and this
// program both have to wait for the disk, and it should not be busy with old work then.
func flush(limit time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if dir, err := os.Open(journals); err == nil {
			unix.Syncfs(int(dir.Fd()))
			dir.Close()
		}
	}()
	select {
	case <-done:
	case <-time.After(limit):
	}
}
