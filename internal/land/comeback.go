package land

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// A machine that goes back to a point has the TCP clock of that moment again. Whoever heard from it since, if only the
// answer to a keepalive probe, which Docker's own proxy sends every 15 seconds, takes what it says now for old packets and
// drops them, until that clock has caught up: as long as the point is old. virtax does set the time of day of a machine
// that comes back, so the leap of that says how far the sockets' timestamps have to go ahead.

// leap is how far the time of day is from the clock that only counts on. It changes when the time of day is set.
func leap() time.Duration {
	var day, on unix.Timespec
	unix.ClockGettime(unix.CLOCK_REALTIME, &day)
	unix.ClockGettime(unix.CLOCK_MONOTONIC, &on)
	return time.Duration(day.Nano() - on.Nano())
}

// catchUp moves the timestamps of the container's connections ahead. The container is frozen meanwhile, for some
// milliseconds: a program that used a socket just then would be told that it cannot.
func (a *agent) catchUp(by time.Duration) (int, error) {
	freezer := filepath.Join("/sys/fs/cgroup", a.state.Cgroup, "cgroup.freeze")
	if was, err := os.ReadFile(freezer); err != nil {
		return 0, err
	} else if strings.TrimSpace(string(was)) == "0" {
		if err := os.WriteFile(freezer, []byte("1"), 0); err != nil {
			return 0, err
		}
		defer os.WriteFile(freezer, []byte("0"), 0)
	}
	for end := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		now, err := os.ReadFile(filepath.Join(filepath.Dir(freezer), "cgroup.events"))
		if err != nil {
			return 0, err
		}
		if strings.Contains(string(now), "frozen 1") {
			break
		}
		if time.Now().After(end) {
			return 0, fmt.Errorf("the container cannot be frozen")
		}
	}
	pids, err := processes(a.state.Cgroup)
	if err != nil {
		return 0, err
	}
	done, seen := 0, map[string]bool{}
	for _, pid := range pids {
		n, _ := strconv.Atoi(pid)
		process, err := unix.PidfdOpen(n, 0)
		if err != nil {
			continue
		}
		dir := filepath.Join("/proc", pid, "fd")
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
			if moved, err := ahead(fd, by); err != nil {
				fmt.Fprintf(os.Stderr, "transplant: the timestamps of socket %s of process %s: %v\n", d.Name(), pid, err)
			} else if moved {
				done++
			}
			unix.Close(fd)
		}
		unix.Close(process)
	}
	return done, nil
}

// ahead moves the timestamps that a TCP connection sends. Other sockets are left alone.
func ahead(fd int, by time.Duration) (bool, error) {
	info, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
	const timestamps, closed, listen = 1, 7, 10
	if err != nil || info.State == closed || info.State == listen || info.Options&timestamps == 0 {
		return false, nil
	}
	reuse, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR)
	if err != nil {
		return false, err
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR, unix.TCP_REPAIR_ON); err != nil {
		return false, err
	}
	stamp, err := unix.GetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_TIMESTAMP)
	if err == nil {
		// The lowest bit is not part of the time. It says that this connection counts microseconds and not milliseconds.
		unit := time.Millisecond
		if stamp&1 != 0 {
			unit = time.Microsecond
		}
		next := uint32(stamp)&^1 + uint32(by/unit+2)&^1 | uint32(stamp)&1
		err = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_TIMESTAMP, int(int32(next)))
	}
	if off := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR, unix.TCP_REPAIR_OFF_NO_WP); off != nil {
		return false, off
	}
	// Leaving repair mode clears this.
	unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, reuse)
	return err == nil, err
}
