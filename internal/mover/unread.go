package mover

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"

	"transplant/internal/wire"
)

// CRIU drops what a UDP socket has received and the program has not read yet. UDP allows that, but the usual victim is the
// answer to a question about a name: Docker gives it while the program stands still, and a program that never gets it asks
// again only seconds later. So the mover takes a copy of what is unread, and the agent delivers it after the restore. The
// original keeps its own, for if it has to go on.

const mostUnread = 4 << 20 // bytes, of all sockets together

// unread copies what the container's UDP sockets hold. The container has to be paused.
func (c *container) unread() (all []wire.Datagram, err error) {
	const connected, not = 1, 7
	holds := map[string]bool{}
	err = c.sockets(unix.IPPROTO_UDP, 1<<connected|1<<not, func(_ byte, toRead, _, inode uint32) {
		if toRead > 0 {
			holds[fmt.Sprintf("socket:[%d]", inode)] = true
		}
	})
	if err != nil || len(holds) == 0 {
		return nil, err
	}
	pids, err := c.processes()
	if err != nil {
		return nil, err
	}
	for _, pid := range pids {
		process, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue
		}
		dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
		list, _ := os.ReadDir(dir)
		for _, d := range list {
			to, err := os.Readlink(filepath.Join(dir, d.Name()))
			if err != nil || !holds[to] {
				continue
			}
			delete(holds, to)
			number, _ := strconv.Atoi(d.Name())
			fd, err := unix.PidfdGetfd(process, number, 0)
			if err != nil {
				continue
			}
			all = append(all, peek(fd)...)
			unix.Close(fd)
		}
		unix.Close(process)
	}
	size := 0
	for i, d := range all {
		if size += len(d.Body); size > mostUnread {
			return all[:i], nil
		}
	}
	return all, nil
}

// peek reads all datagrams that wait in a socket, and leaves them there.
func peek(fd int) (all []wire.Datagram) {
	own, err := unix.Getsockname(fd)
	if err != nil {
		return nil
	}
	to := address(own)
	// The socket itself counts how far it was peeked into. It is the program's socket too, so that is put back.
	was, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_PEEK_OFF)
	if err != nil || unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_PEEK_OFF, 0) != nil {
		return nil
	}
	defer unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_PEEK_OFF, was)
	buf := make([]byte, 1<<16)
	for size := 0; size <= mostUnread; {
		n, _, _, sender, err := unix.Recvmsg(fd, buf, nil, unix.MSG_PEEK|unix.MSG_DONTWAIT)
		if err != nil {
			break
		}
		if from := address(sender); from.IsValid() && to.IsValid() {
			all = append(all, wire.Datagram{From: from, To: to, Body: append([]byte{}, buf[:n]...)})
		}
		size += n + 512
	}
	return all
}

func address(a unix.Sockaddr) netip.AddrPort {
	switch a := a.(type) {
	case *unix.SockaddrInet4:
		return netip.AddrPortFrom(netip.AddrFrom4(a.Addr), uint16(a.Port))
	case *unix.SockaddrInet6:
		return netip.AddrPortFrom(netip.AddrFrom16(a.Addr).Unmap(), uint16(a.Port))
	}
	return netip.AddrPort{}
}
