package mover

import (
	"net"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The first thread stands for the whole process in /proc. It stays with the main goroutine, so that no test takes it to another
// network and leaves it there.
func init() { runtime.LockOSThread() }

func TestConnections(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	// A network of its own, or the sockets of whatever else runs here would be counted too. It belongs to this thread only.
	runtime.LockOSThread()
	if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		t.Skip(err)
	}
	if out, err := exec.Command("ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
		t.Skipf("%v: %s", err, out)
	}
	c := &container{PID: unix.Gettid()}
	count := func() [3]int {
		t.Helper()
		half, unaccepted, unacknowledged, err := c.connections()
		if err != nil {
			t.Fatal(err)
		}
		return [3]int{half, unaccepted, unacknowledged}
	}
	before := count()
	for _, address := range []string{"127.0.0.1:0", "[::1]:0"} {
		l, err := net.Listen("tcp", address)
		if err != nil {
			t.Skip(err)
		}
		defer l.Close()
		client, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		time.Sleep(10 * time.Millisecond)
		if now := count(); now != [3]int{before[0], before[1] + 1, before[2]} {
			t.Fatalf("%s: one connection waits to be accepted, but it counts %v after %v", address, now, before)
		}
		server, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		if now := count(); now != before {
			t.Fatalf("%s: accepted, but it counts %v after %v", address, now, before)
		}
		// More than the other side takes: some of it stays on its way.
		server.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
		server.Write(make([]byte, 64<<20))
		if now := count(); now != [3]int{before[0], before[1], before[2] + 1} {
			t.Fatalf("%s: data is on its way, but it counts %v after %v", address, now, before)
		}
		client.Close()
		server.Close()
		for end := time.Now().Add(5 * time.Second); count() != before; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: closed, but it still counts %v after %v", address, count(), before)
			}
		}
	}
}
