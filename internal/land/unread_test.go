package land

import (
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/wire"
)

// A datagram that is given back arrives, and comes from who sent it first, also if that is far away.
func TestPacket(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	raw, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW, unix.IPPROTO_RAW)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(raw)
	for _, bind := range []string{"127.0.0.1:0", "0.0.0.0:0", "[::]:0"} {
		in, err := net.ListenPacket("udp", bind)
		if err != nil {
			t.Skip(err)
		}
		defer in.Close()
		to := netip.MustParseAddrPort(in.LocalAddr().String())
		for _, from := range []string{"127.0.0.11:53", "192.0.2.7:5353"} {
			for _, size := range []int{0, 5, 60000} {
				d := wire.Datagram{From: netip.MustParseAddrPort(from), To: to, Body: make([]byte, size)}
				if to.Addr() == netip.IPv6Unspecified() {
					d.To = netip.AddrPortFrom(netip.IPv6Unspecified(), to.Port())
				}
				p, address, ok := packet(d)
				if !ok {
					t.Fatalf("%s: no packet for %s", bind, d.To)
				}
				if err := unix.Sendto(raw, p, 0, &unix.SockaddrInet4{Addr: address}); err != nil {
					t.Fatal(err)
				}
				buf := make([]byte, 1<<16)
				in.SetReadDeadline(time.Now().Add(time.Second))
				n, sender, err := in.ReadFrom(buf)
				if err != nil || n != size {
					t.Fatalf("%s from %s: %d bytes and not %d: %v", bind, from, n, size, err)
				}
				if s := sender.(*net.UDPAddr).AddrPort(); netip.AddrPortFrom(s.Addr().Unmap(), s.Port()).String() != from {
					t.Fatalf("%s: it came from %s and not from %s", bind, s, from)
				}
			}
		}
	}
}
