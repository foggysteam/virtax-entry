package wire

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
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
	const size, token = 32 << 20, "0123456789abcdef0123456789abcdef"
	got := make(chan int64, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		sealed, err := Accept(conn.(*net.TCPConn), token)
		if err != nil {
			return
		}
		conn = sealed
		defer conn.Close()
		var q Request
		Read(conn, &q)
		Write(conn, Reply{})
		time.Sleep(silence + 2*time.Second)
		n, _ := io.Copy(io.Discard, conn)
		got <- n
	}()
	conn, err := Client{Address: l.Addr().String(), Token: token, Patient: true}.Stream(context.Background(), "files", nil)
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

// A machine with too much to do answers late. How long that may take depends on whether somebody waits.
func TestReach(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	const token = "0123456789abcdef0123456789abcdef"
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				time.Sleep(silence + time.Second)
				sealed, err := Accept(conn.(*net.TCPConn), token)
				if err != nil {
					return
				}
				defer sealed.Close()
				var q Request
				Read(sealed, &q)
				Write(sealed, Reply{})
			}()
		}
	}()
	hurried, patient := make(chan error, 1), make(chan error, 1)
	for reach, done := range map[time.Duration]chan error{0: hurried, 15 * time.Second: patient} {
		go func() {
			done <- Client{Address: l.Addr().String(), Token: token, Reach: reach}.Call(t.Context(), "status", nil, nil)
		}()
	}
	if err := <-hurried; err == nil {
		t.Error("it waited for longer than somebody may have to")
	}
	if err := <-patient; err != nil {
		t.Error("it gave up:", err)
	}
}

// The memory that crosses a network must not be readable there, and nobody without the token may take it or give it.
func TestSealed(t *testing.T) {
	const token, secret = "0123456789abcdef0123456789abcdef", "the program's memory"
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	seen := make(chan string, 1) // by somebody on the way
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				tap, _ := net.Listen("tcp4", "127.0.0.1:0")
				go func() {
					c, _ := tap.Accept()
					agent, err := Accept(c.(*net.TCPConn), token)
					if err != nil {
						c.Close()
						return
					}
					defer agent.Close()
					var q Request
					if Read(agent, &q) == nil && q.Token == token {
						Write(agent, Reply{Result: q.Args})
					}
				}()
				on, _ := net.Dial("tcp4", tap.Addr().String())
				var all bytes.Buffer
				go func() { io.Copy(conn, on); conn.Close() }()
				io.Copy(on, io.TeeReader(conn, &all))
				on.Close()
				select {
				case seen <- all.String():
				default:
				}
			}()
		}
	}()
	var got string
	if err := (Client{Address: l.Addr().String(), Token: token}).Call(context.Background(), "x", secret, &got); err != nil || got != secret {
		t.Fatalf("got %q, %v", got, err)
	}
	if on := <-seen; len(on) < 100 || strings.Contains(on, secret) || strings.Contains(on, token) {
		t.Fatalf("on the way one can read %q", on)
	}
	if err := (Client{Address: l.Addr().String(), Token: "another token, which is just as long"}).Call(context.Background(), "x", secret, &got); err == nil {
		t.Fatal("somebody without the token was answered")
	}
	plain, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	Write(plain, Request{Token: token, Op: "x", Args: []byte("1")})
	plain.SetReadDeadline(time.Now().Add(5 * time.Second))
	if err := Read(plain, &Reply{}); err == nil {
		t.Fatal("a request that anybody could have read was answered")
	}
}
