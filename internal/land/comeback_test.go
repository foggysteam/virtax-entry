package land

import (
	"net"
	"os"
	"testing"
	"time"
)

// A connection whose one side goes 3 seconds back, as a machine does that starts from a point: the other side hears nothing
// of it any more, and hears it again once the timestamps are ahead.
func TestAhead(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	client, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	move := func(by time.Duration) {
		t.Helper()
		raw, err := server.(*net.TCPConn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		raw.Control(func(fd uintptr) {
			if moved, err := ahead(int(fd), by); err != nil || !moved {
				t.Fatalf("moved %v, %v", moved, err)
			}
		})
	}
	hears := func(within time.Duration) bool {
		t.Helper()
		if _, err := server.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		client.SetReadDeadline(time.Now().Add(within))
		_, err := client.Read(make([]byte, 8))
		return err == nil
	}
	if !hears(time.Second) {
		t.Fatal("the connection does not work at all")
	}
	move(-3 * time.Second)
	if hears(time.Second) {
		t.Fatal("a side that went back is still heard: this test shows nothing")
	}
	move(3 * time.Second)
	if !hears(2 * time.Second) {
		t.Fatal("not heard after its timestamps went ahead")
	}
}
