package mover

import (
	"bytes"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// What waits in a socket is copied, all of it, and the program still reads it afterwards as if nobody had looked.
func TestPeek(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	for _, bind := range []string{"127.0.0.1:0", "0.0.0.0:0", "[::]:0"} {
		in, err := net.ListenPacket("udp", bind)
		if err != nil {
			t.Skip(err)
		}
		defer in.Close()
		port := in.LocalAddr().(*net.UDPAddr).Port
		out, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err != nil {
			t.Fatal(err)
		}
		defer out.Close()
		sent := [][]byte{[]byte("one"), {}, bytes.Repeat([]byte("x"), 60000), []byte("last")}
		for _, m := range sent {
			out.Write(m)
		}
		raw, _ := in.(*net.UDPConn).SyscallConn()
		raw.Control(func(fd uintptr) {
			for range 2 { // the second look sees the same, but for the empty one: the kernel passes over it once it was seen
				all := peek(int(fd))
				var got [][]byte
				for _, d := range all {
					if d.From.String() != out.LocalAddr().String() || int(d.To.Port()) != port {
						t.Errorf("%s: from %s to %s", bind, d.From, d.To)
					}
					if len(d.Body) > 0 {
						got = append(got, d.Body)
					}
				}
				if want := [][]byte{sent[0], sent[2], sent[3]}; !slices.EqualFunc(got, want, bytes.Equal) {
					t.Errorf("%s: %d datagrams seen, not the %d that wait", bind, len(got), len(want))
				}
			}
			if off, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PEEK_OFF); off != -1 || err != nil {
				t.Errorf("%s: the socket was left changed: %d, %v", bind, off, err)
			}
		})
		buf := make([]byte, 1<<16)
		for i, m := range sent {
			in.SetReadDeadline(time.Now().Add(time.Second))
			if n, _, err := in.ReadFrom(buf); err != nil || !bytes.Equal(buf[:n], m) {
				t.Fatalf("%s: datagram %d is not there any more: %d bytes, %v", bind, i, n, err)
			}
		}
	}
}

// The sockets are found among all processes of the container, and only those that hold something.
func TestUnread(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	own, err := os.ReadFile("/proc/self/cgroup")
	_, cgroup, ok := strings.Cut(strings.TrimSpace(string(own)), "0::")
	if err != nil || !ok {
		t.Skip("no cgroup v2")
	}
	in, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := net.Dial("udp4", in.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	c := &container{PID: os.Getpid(), Cgroup: cgroup}
	mine := func() (n int) {
		t.Helper()
		all, err := c.unread()
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range all {
			if d.From.String() == out.LocalAddr().String() && d.To.String() == in.LocalAddr().String() && string(d.Body) == "unread" {
				n++
			}
		}
		return n
	}
	if n := mine(); n != 0 {
		t.Fatalf("nothing was sent, and %d are unread", n)
	}
	out.Write([]byte("unread"))
	out.Write([]byte("unread"))
	if n := mine(); n != 2 {
		t.Fatalf("two were sent, and %d are unread", n)
	}
	buf := make([]byte, 100)
	in.ReadFrom(buf)
	in.ReadFrom(buf)
	if n := mine(); n != 0 {
		t.Fatalf("both were read, and %d are unread", n)
	}
}
