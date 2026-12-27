package mover

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"

	"transplant/internal/tcp"
	"transplant/internal/wire"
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
	return c.diagnose(protocol, 0, states, func(m []byte) {
		each(m[1], binary.NativeEndian.Uint32(m[56:]), binary.NativeEndian.Uint32(m[60:]), binary.NativeEndian.Uint32(m[68:]))
	})
}

// waiting names the connections on which the other side spoke last, so that it may wait for an answer. A connection that was
// restored does not know that any more, and nobody may take the container for one that has nothing to do.
func (c *container) waiting() (all []wire.Ends, err error) {
	const established, closeWait, info = 1, 8, 2 // INET_DIAG_INFO
	err = c.diagnose(unix.IPPROTO_TCP, 1<<(info-1), 1<<established|1<<closeWait, func(m []byte) {
		end := func(port, address int) netip.AddrPort {
			ip, _ := netip.AddrFromSlice(m[address : address+16])
			if m[0] == unix.AF_INET {
				ip = netip.AddrFrom4([4]byte(m[address:]))
			}
			return netip.AddrPortFrom(ip.Unmap(), binary.BigEndian.Uint16(m[port:]))
		}
		for rest := m[72:]; len(rest) >= 4; { // struct nlattr
			size, kind := int(binary.NativeEndian.Uint16(rest)), binary.NativeEndian.Uint16(rest[2:])
			if size < 4 || size > len(rest) {
				return
			}
			if t := (tcp.Info{}); kind == info && t.Read(rest[4:size]) && t.Asked() {
				all = append(all, wire.Ends{Here: end(4, 8), There: end(6, 24)})
			}
			rest = rest[min((size+3)&^3, len(rest)):]
		}
	})
	return all, err
}

// diagnose asks the kernel for the container's sockets in these states, and gives each struct inet_diag_msg, with what was
// asked for behind it.
func (c *container) diagnose(protocol, more byte, states uint32, each func(m []byte)) error {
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
		q[16], q[17], q[18] = family, protocol, more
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
					each(m.Data)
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
