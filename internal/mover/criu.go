package mover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/ckpt"
	"transplant/internal/wire"
)

var errUnasked = errors.New("CRIU did not say when it had stopped the container. Has somebody else paused it?")

func (c *container) scratch() string         { return "/run/transplant/" + c.short() }
func (c *container) images(round int) string { return filepath.Join(c.scratch(), strconv.Itoa(round)) }

// dump writes a round of the checkpoint. The memory goes straight to the machine: CRIU gets the connection to its agent, and
// CRIU on the other side writes what arrives. Only the small images stay here. All rounds but the last leave the container
// running and note which pages it writes from then on.
func (m *move) dump(ctx context.Context, round int, last bool) (ckpt.Dumped, error) {
	c, dir := m.c, m.c.images(round)
	ctx, cut := context.WithCancelCause(ctx)
	defer cut(nil)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ckpt.Dumped{}, err
	}
	conn, err := m.agent.Stream(ctx, "pages", wire.Pages{Round: round})
	if err != nil {
		return ckpt.Dumped{}, err
	}
	defer conn.Close()
	socket, err := conn.File()
	if err != nil {
		return ckpt.Dumped{}, err
	}
	defer socket.Close()
	if err := unix.SetNonblock(int(socket.Fd()), false); err != nil {
		return ckpt.Dumped{}, err
	}
	var ns unix.Stat_t
	if err := unix.Stat(fmt.Sprintf("/proc/%d/ns/net", c.PID), &ns); err != nil {
		return ckpt.Dumped{}, err
	}
	args := []string{"pre-dump"}
	if last {
		// The container is paused, and stays so: CRIU thaws it only while it holds every process by ptrace itself.
		args = []string{"dump", "--leave-running", "--last-dump"}
	}
	args = append(args, "--tree", strconv.Itoa(c.PID), "--images-dir", dir, "--log-file", "dump.log", "-v2",
		"--track-mem", "--page-server", "--ps-socket", "3",
		"--freeze-cgroup", "/sys/fs/cgroup"+c.Cgroup, "--manage-cgroups=soft",
		"--tcp-established", "--ext-unix-sk", "--file-locks", "--shell-job", "--ghost-limit", strconv.Itoa(ghosts),
		// The gate is shut, so CRIU has nothing to lock. What it does not lock, a crash cannot leave locked.
		"--network-lock", "skip",
		"--root", c.Sources[0], "--external", fmt.Sprintf("net[%d]:extRootNetNS", ns.Ino))
	if round > 0 {
		args = append(args, "--prev-images-dir", fmt.Sprintf("../%d", round-1))
	}
	for _, t := range c.Trees[1:] {
		args = append(args, "--external", fmt.Sprintf("mnt[%s]:%s", t.At, t.At))
	}
	for _, path := range c.Masked {
		// The runtime hides a file by mounting /dev/null over it, and a directory by an empty file system.
		if st, err := os.Stat(fmt.Sprintf("/proc/%d/root%s", c.PID, path)); err == nil && !st.IsDir() {
			args = append(args, "--external", fmt.Sprintf("mnt[%s]:/dev/null", path))
		}
	}
	// A CRIU that is killed can take the program down with it: its own code may be running in there. So nothing here kills it,
	// and it does not hear a signal that is meant for everybody. When the connection is cut it ends by itself, and puts all back.
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", `trap "" HUP INT TERM; exec "$0" "$@"`, m.CRIU}, args...)...)
	cmd.Cancel = func() error {
		unix.Shutdown(int(socket.Fd()), unix.SHUT_RDWR)
		return nil
	}
	cmd.WaitDelay = 15 * time.Second // then it is killed after all. The program must not stand still for ever
	cmd.ExtraFiles = []*os.File{socket}
	stopped := make(chan error, 1)
	// How long a round may hold the program. Before CRIU lets it go on, it asks the machine for each process what that has of the round before,
	// and waits for each answer.
	pids, _ := c.processes()
	var trip time.Duration
	if info, err := unix.GetsockoptTCPInfo(int(socket.Fd()), unix.IPPROTO_TCP, unix.TCP_INFO); err == nil {
		trip = time.Duration(info.Rtt) * time.Microsecond
	}
	most := min(m.HeldAtMost, holds(m.needs(), len(pids), trip))
	if last {
		stopped <- nil // since long, and pause has seen to it
	} else {
		// CRIU says when it has stopped them, and waits until the disk has done what it still does for them.
		pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return ckpt.Dumped{}, err
		}
		ours, theirs := os.NewFile(uintptr(pair[0]), "ours"), os.NewFile(uintptr(pair[1]), "theirs")
		cmd.ExtraFiles, cmd.Env = append(cmd.ExtraFiles, theirs), append(os.Environ(), "CRIU_STOPPED_FD=4")
		defer theirs.Close()
		go func() {
			defer ours.Close() // which tells CRIU to give up, if it still waits
			word := make([]byte, 1)
			if _, err := ours.Read(word); err != nil {
				stopped <- errUnasked
				return
			}
			die("memory", "stopped")
			err := m.landed(ctx, min(m.HeldAtMost, 8*time.Second)) // after 10 CRIU gives up, and lets them go on
			if err == nil {
				m.files.Landed = time.Now()
				_, err = ours.Write(word)
			}
			stopped <- err
			for end := time.Now().Add(most); err == nil && ctx.Err() == nil && c.held(); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					cut(fmt.Errorf("a copy of its memory while it runs held it still for more than %s. It has %d processes, and the way to the machine and back takes %s. With --no-precopy all of it is copied while it stands still", most.Round(100*time.Millisecond), len(pids), trip.Round(100*time.Microsecond)))
				}
			}
		}()
	}
	// CRIU has helpers, and one that lost its CRIU can stay for ever. So nothing here waits for a pipe that such a helper
	// holds, and all of them end when CRIU does.
	said, err := os.Create(filepath.Join(dir, "said"))
	if err != nil {
		return ckpt.Dumped{}, err
	}
	defer said.Close()
	cmd.Stdout, cmd.Stderr = said, said
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	for _, f := range cmd.ExtraFiles[1:] {
		f.Close() // so that the other end hears when CRIU ends
	}
	if err == nil {
		err = cmd.Wait()
		unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		if why := <-stopped; why != nil && (err == nil || why != errUnasked) { // or it ended before that, and says itself why
			return ckpt.Dumped{}, why
		}
	}
	if err != nil {
		raw, _ := os.ReadFile(said.Name())
		out := string(raw) + logged(filepath.Join(dir, "dump.log"))
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		} else if strings.Contains(out, "page-server") || strings.Contains(out, "page server") { // the other side has ended, and knows why
			soon, enough := context.WithTimeout(ctx, 5*time.Second)
			if why := m.agent.Call(soon, "pages-done", wire.Pages{Round: round}, nil); errors.Is(why, unix.ECONNREFUSED) {
				err = fmt.Errorf("%w: what receives it in the machine has ended, probably because the machine has too little memory. Give it more with --memory", err)
			} else if why != nil {
				err = fmt.Errorf("%w: in the machine: %w", err, why)
			}
			enough()
		}
		return ckpt.Dumped{}, fmt.Errorf("criu %s: %w: %s", args[0], err, out)
	}
	if err := m.agent.Call(ctx, "pages-done", wire.Pages{Round: round}, nil); err != nil {
		return ckpt.Dumped{}, err
	}
	// What is known about each page of shared memory takes 1% of its size, and only the last round is asked for it.
	old, _ := filepath.Glob(filepath.Join(c.images(round-1), "shmem-tags-*"))
	for _, name := range old {
		os.Remove(name)
	}
	return ckpt.Stats(dir)
}

// holds is the longest that a round may hold a program that needs so much memory, has so many processes, and is so far from its machine.
func holds(memory int64, processes int, trip time.Duration) time.Duration {
	return 4*time.Second + time.Duration(float64(memory)/gib*float64(time.Second)) + 2*time.Duration(processes)*trip
}

// cut ends a CRIU that has lost its mover, in the way that dump does.
func cut(pid int, agent string) {
	if name, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); !strings.HasPrefix(string(name), "criu") {
		return
	}
	process, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return
	}
	defer unix.Close(process)
	fd, err := unix.PidfdGetfd(process, 3, 0)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	if peer, err := unix.Getpeername(fd); err == nil {
		if to, ok := peer.(*unix.SockaddrInet4); ok && strings.HasSuffix(agent, fmt.Sprintf(":%d", to.Port)) {
			unix.Shutdown(fd, unix.SHUT_RDWR)
		}
	}
}

func logged(path string) string {
	raw, _ := os.ReadFile(path)
	var found []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "Error") {
			found = append(found, line)
		}
	}
	return "\n" + strings.Join(found[max(0, len(found)-8):], "\n")
}

// mend undoes what a CRIU that was killed in the middle of a dump leaves behind in the container's sockets. CRIU's own code
// inside the processes ends by itself when its other side is gone, but a TCP socket stays in repair mode, in which it
// neither sends nor receives, and a Unix socket keeps the place where CRIU looked at its queue.
func (c *container) mend() (int, error) {
	pids, err := c.processes()
	if err != nil {
		return 0, err
	}
	mended, seen := 0, map[string]bool{}
	for _, pid := range pids {
		process, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue
		}
		dir := fmt.Sprintf("/proc/%d/fd", pid)
		list, _ := os.ReadDir(dir)
		for _, d := range list {
			to, err := os.Readlink(filepath.Join(dir, d.Name()))
			if err != nil || !strings.HasPrefix(to, "socket:") || seen[to] {
				continue
			}
			seen[to] = true
			number, _ := strconv.Atoi(d.Name())
			fd, err := unix.PidfdGetfd(process, number, 0)
			if err != nil {
				continue
			}
			if on, err := unix.GetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR); err == nil && on != 0 {
				if err := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR, unix.TCP_REPAIR_OFF); err != nil {
					return mended, fmt.Errorf("socket %s of process %d stays in repair mode: %w", d.Name(), pid, err)
				}
				// Leaving repair mode also clears this, and nearly every server had it set.
				unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
				mended++
			}
			if family, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DOMAIN); err == nil && family == unix.AF_UNIX {
				if at, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_PEEK_OFF); err == nil && at >= 0 {
					unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_PEEK_OFF, -1)
					mended++
				}
			}
			unix.Close(fd)
		}
		unix.Close(process)
	}
	return mended, nil
}

var errUnaccepted = errors.New("clients have connected that the container does not accept, and such a connection cannot be carried over")

var errStrangers = errors.New("processes that did not come from the container's first one, such as a docker exec or a health check, keep running in it")

// held says whether CRIU holds the program. It freezes all of it, then holds each process as a debugger does, and only then thaws it. So
// whoever looks in this order finds one or the other.
func (c *container) held() bool {
	frozen, _ := os.ReadFile("/sys/fs/cgroup" + c.Cgroup + "/cgroup.freeze")
	return string(bytes.TrimSpace(frozen)) == "1" || traced(c.PID)
}

// traced says whether somebody holds a process as a debugger does.
func traced(pid int) bool {
	raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	_, by, found := strings.Cut(string(raw), "\nTracerPid:\t")
	return found && !strings.HasPrefix(by, "0\n")
}
