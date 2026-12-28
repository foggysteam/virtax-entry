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
	for buf := make([]byte, 128); ctx.Err() == nil; {
		n, from, err := unix.Recvfrom(fd, buf, 0)
		if err == unix.EAGAIN || err == unix.EINTR {
			continue
		} else if err != nil {
			return err
		}
		if ll, ok := from.(*unix.SockaddrLinklayer); ok && ll.Pkttype != unix.PACKET_OUTGOING {
			for i, l := range c.Links {
				if a := l.answer(buf[:n]); a != nil && c.isOn(i, ll.Ifindex) {
					unix.Sendto(fd, a, 0, &unix.SockaddrLinklayer{Ifindex: ll.Ifindex}) // or it asks again
				}
			}
		}
	}
	return nil
}

// isOn says whether a network of the container has this device as its bridge now. docker compose may have made it again meanwhile.
func (c *container) isOn(network, device int) bool {
	j, err := readJournal(c.dir())
	if err != nil || network >= len(j.Container.Links) {
		return false
	}
	bridge, err := net.InterfaceByName(j.Container.Links[network].Bridge)
	return err == nil && bridge.Index == device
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

// questions are those that the bridge would ask for this link's address, one from each of its own addresses.
func (l link) questions() (all [][]byte) {
	bridge, err := net.InterfaceByName(l.Bridge)
	if err != nil {
		return nil
	}
	own, _ := bridge.Addrs()
	for _, a := range own {
		if from, ok := a.(*net.IPNet); ok && from.IP.To4() != nil && len(bridge.HardwareAddr) == 6 && net.ParseIP(l.ip()).To4() != nil {
			q := binary.BigEndian.AppendUint64(nil, 0x0001_0800_0604_0001)
			q = append(append(q, bridge.HardwareAddr...), from.IP.To4()...)
			q = append(append(q, make([]byte, 6)...), net.ParseIP(l.ip()).To4()...)
			all = append(all, append(q, make([]byte, 46-len(q))...))
		}
	}
	return all
}

func ntohs(n uint16) uint16 { return n>>8 | n<<8 }
