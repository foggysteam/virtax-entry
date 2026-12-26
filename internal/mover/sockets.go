package mover

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// connections counts those that are half open, the listening sockets whose connections wait to be accepted, and those with
// data on its way.
func (c *container) connections() (half, unaccepted, unacknowledged int, err error) {
	const synRecv, established, listen = 3, 1, 10
	err = c.sockets(unix.IPPROTO_TCP, 1<<synRecv|1<<established|1<<listen, func(state byte, toRead, toSend, _ uint32) {
		switch {
		case state == synRecv:
			half++
		case state == listen && toRead > 0: // of a listening socket, this is how many wait
			unaccepted++
		case state == established && toSend > 0:
			unacknowledged++
		}
	})
	return
}

// sockets asks the kernel for the container's sockets in these states. /proc/net/tcp says the same, but also names every
// connection that was closed in the last minute, and for a busy server that takes longer than all else in a pause.
func (c *container) sockets(protocol byte, states uint32, each func(state byte, toRead, toSend, inode uint32)) error {
	fd, err := c.diagnosis()
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	buf := make([]byte, 1<<16)
	for _, family := range []byte{unix.AF_INET, unix.AF_INET6} {
		// struct nlmsghdr, and struct inet_diag_req_v2 with nothing said about addresses
		q := make([]byte, 16+56)
		binary.NativeEndian.PutUint32(q[0:], uint32(len(q)))
		binary.NativeEndian.PutUint16(q[4:], unix.SOCK_DIAG_BY_FAMILY)
		binary.NativeEndian.PutUint16(q[6:], unix.NLM_F_REQUEST|unix.NLM_F_DUMP)
		q[16], q[17] = family, protocol
		binary.NativeEndian.PutUint32(q[20:], states)
		if err := unix.Sendto(fd, q, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
			return fmt.Errorf("asking for its connections: %w", err)
		}
		for done := false; !done; {
			n, _, err := unix.Recvfrom(fd, buf, 0)
			if err != nil {
				return fmt.Errorf("reading its connections: %w", err)
			}
			answers, err := syscall.ParseNetlinkMessage(buf[:n])
			if err != nil {
				return fmt.Errorf("reading its connections: %w", err)
			}
			for _, m := range answers {
				switch {
				case m.Header.Type == unix.NLMSG_ERROR && len(m.Data) >= 4:
					return fmt.Errorf("the kernel does not list its connections: %w", unix.Errno(-int32(binary.NativeEndian.Uint32(m.Data))))
				case m.Header.Type == unix.NLMSG_DONE:
					done = true
				case len(m.Data) >= 72: // struct inet_diag_msg
					each(m.Data[1], binary.NativeEndian.Uint32(m.Data[56:]), binary.NativeEndian.Uint32(m.Data[60:]), binary.NativeEndian.Uint32(m.Data[68:]))
				}
			}
		}
	}
	return nil
}

// diagnosis opens a socket in the container's network that the kernel answers questions about sockets on. The thread that
// entered it is thrown away afterwards.
func (c *container) diagnosis() (fd int, err error) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		var ns *os.File
		if ns, err = os.Open(fmt.Sprintf("/proc/%d/ns/net", c.PID)); err != nil {
			return
		}
		defer ns.Close()
		if err = unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err != nil {
			return
		}
		fd, err = unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	}()
	<-done
	return fd, err
}
