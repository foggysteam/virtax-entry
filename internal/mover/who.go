package mover

import (
	"context"
	"encoding/binary"
	"net"

	"golang.org/x/sys/unix"
)

// answerWho tells the neighbours of a container that sleeps its hardware address when they ask for it. It cannot do that itself. One
// that has just started would find no way to it otherwise, and could not wake it. This host's own questions stay without an answer, so
// that what waits here goes on waiting. It ends with ctx.
func (c *container) answerWho(ctx context.Context) error {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, int(ntohs(unix.ETH_P_ARP)))
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 200_000}); err != nil {
		return err
	}
	at := map[int]link{}
	for _, l := range c.links() {
		if bridge, err := net.InterfaceByName(l.Bridge); err == nil {
			at[bridge.Index] = l
		}
	}
	for buf := make([]byte, 128); ctx.Err() == nil; {
		n, from, err := unix.Recvfrom(fd, buf, 0)
		if err == unix.EAGAIN || err == unix.EINTR {
			continue
		} else if err != nil {
			return err
		}
		if ll, ok := from.(*unix.SockaddrLinklayer); ok && ll.Pkttype != unix.PACKET_OUTGOING {
			if l, ours := at[ll.Ifindex]; ours {
				if a := l.answer(buf[:n]); a != nil {
					unix.Sendto(fd, a, 0, &unix.SockaddrLinklayer{Ifindex: ll.Ifindex}) // or it asks again
				}
			}
		}
	}
	return nil
}

// answer is the one to an ARP question for this link's address, or nil.
func (l link) answer(q []byte) []byte {
	const header, size = 14, 14 + 28
	mac, err := net.ParseMAC(l.MAC)
	own := net.ParseIP(l.ip()).To4()
	if err != nil || own == nil || len(q) < size || binary.BigEndian.Uint64(q[header:]) != 0x0001_0800_0604_0001 || !own.Equal(net.IP(q[header+24:size])) {
		return nil
	}
	who := q[header+8 : header+18] // its hardware address, and its own
	a := append(append(append([]byte{}, who[:6]...), mac...), 8, 6)
	a = binary.BigEndian.AppendUint64(a, 0x0001_0800_0604_0002)
	return append(append(append(a, mac...), own...), who...)
}

func ntohs(n uint16) uint16 { return n>>8 | n<<8 }
