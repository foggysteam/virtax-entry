package land

import (
	"encoding/binary"
	"errors"
	"net/netip"

	"golang.org/x/sys/unix"

	"transplant/internal/wire"
)

// deliver gives the container's UDP sockets again what they had received before the move and not read. It goes by a raw
// socket within the container's network, so that each datagram comes from who sent it first.
func deliver(all []wire.Datagram) error {
	if len(all) == 0 {
		return nil
	}
	return inside(func() error {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_RAW)
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		var failed []error
		for _, d := range all {
			if p, to, ok := packet(d); ok {
				failed = append(failed, unix.Sendto(fd, p, 0, &unix.SockaddrInet4{Addr: to}))
			}
		}
		return errors.Join(failed...)
	})
}

// packet is a datagram with its IP and UDP headers. The kernel fills in the lengths and the checksum of the first, and the
// second needs none within one machine.
func packet(d wire.Datagram) (p []byte, to [4]byte, ok bool) {
	receiver := d.To.Addr()
	if receiver.IsUnspecified() { // the socket takes what comes to any address
		receiver = netip.AddrFrom4([4]byte{127, 0, 0, 1})
	}
	if !d.From.Addr().Is4() || !receiver.Is4() || len(d.Body) > 65535-28 {
		return nil, to, false
	}
	from := d.From.Addr().As4()
	to = receiver.As4()
	p = make([]byte, 28, 28+len(d.Body))
	p[0], p[8], p[9] = 4<<4|5, 64, unix.IPPROTO_UDP
	copy(p[12:], from[:])
	copy(p[16:], to[:])
	binary.BigEndian.PutUint16(p[20:], d.From.Port())
	binary.BigEndian.PutUint16(p[22:], d.To.Port())
	binary.BigEndian.PutUint16(p[24:], uint16(8+len(d.Body)))
	return append(p, d.Body...), to, true
}
