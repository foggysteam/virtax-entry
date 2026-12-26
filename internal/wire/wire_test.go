package wire

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// A machine whose disk stands still takes no more data for a while, but it is alive. A patient client goes on with it.
func TestPatient(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	const size = 32 << 20
	got := make(chan int64, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var q Request
		Read(conn, &q)
		Write(conn, Reply{})
		time.Sleep(silence + 2*time.Second)
		n, _ := io.Copy(io.Discard, conn)
		got <- n
	}()
	conn, err := Client{Address: l.Addr().String(), Patient: true}.Stream(context.Background(), "files", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(make([]byte, size)); err != nil {
		t.Fatalf("it gave up: %v", err)
	}
	conn.Close()
	if n := <-got; n != size {
		t.Fatalf("%d of %d bytes arrived", n, size)
	}
}
