package land

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/tcp"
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

// catchUp moves the timestamps of the container's connections ahead.
func (a *agent) catchUp(by time.Duration) (done int, err error) {
	err = a.frozen(func(pid, number string, fd int) {
		if moved, err := ahead(fd, by); err != nil {
			fmt.Fprintf(os.Stderr, "transplant: the timestamps of socket %s of process %s: %v\n", number, pid, err)
		} else if moved {
			done++
		}
	})
	return done, err
}

// ahead moves the timestamps that a TCP connection sends. Other sockets are left alone.
func ahead(fd int, by time.Duration) (moved bool, err error) {
	_, err = tcp.Repaired(fd, func(info *unix.TCPInfo) error {
		const timestamps = 1
		if info.Options&timestamps == 0 {
			return nil
		}
		stamp, err := unix.GetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_TIMESTAMP)
		if err != nil {
			return err
		}
		// The lowest bit is not part of the time. It says that this connection counts microseconds and not milliseconds.
		unit := time.Millisecond
		if stamp&1 != 0 {
			unit = time.Microsecond
		}
		next := uint32(stamp)&^1 + uint32(by/unit+2)&^1 | uint32(stamp)&1
		moved = true
		return unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_TIMESTAMP, int(int32(next)))
	})
	return moved && err == nil, err
}
