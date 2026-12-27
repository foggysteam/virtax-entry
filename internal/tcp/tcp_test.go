package tcp

import (
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func pair(t *testing.T) (client, server *net.TCPConn) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); s.Close() })
	return c.(*net.TCPConn), s.(*net.TCPConn)
}

func look(t *testing.T, conn *net.TCPConn) (c *Connection) {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	raw.Control(func(fd uintptr) { c, err = Look(int(fd)) })
	if err != nil || c == nil {
		t.Fatalf("looked and found %v, %v", c, err)
	}
	return c
}

func say(t *testing.T, from, to *net.TCPConn, text string) {
	t.Helper()
	from.Write([]byte(text))
	to.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(to, make([]byte, len(text))); err != nil {
		t.Fatal(err)
	}
}

func TestLook(t *testing.T) {
	client, server := pair(t)
	a, b := look(t, client), look(t, server)
	if a.Here != b.There || a.Next != b.Expects || a.Expects != b.Next || a.Acked != a.Next {
		t.Fatalf("the two sides do not fit: %+v %+v", a, b)
	}
	time.Sleep(20 * time.Millisecond)
	say(t, client, server, "question")
	now := look(t, server)
	if !now.Asked || now.Same(*b) || now.Expects != b.Expects+8 {
		t.Fatalf("after a question: %+v", now)
	}
	time.Sleep(20 * time.Millisecond)
	say(t, server, client, "answer")
	if now = look(t, server); now.Asked || now.Next != b.Next+6 {
		t.Fatalf("after the answer: %+v", now)
	}
	if now.Unsaid != 0 {
		t.Fatalf("all of it has arrived: %+v", now)
	}
	// Having been looked into, it works as before. And who spoke last is also known if all of it took less than a millisecond.
	for range 20 {
		say(t, client, server, "again")
		if !look(t, server).Asked {
			t.Fatal("a question right after an answer is overlooked")
		}
		say(t, server, client, "yes")
	}
	time.Sleep(100 * time.Millisecond) // until the other side has confirmed the last one
	if look(t, server).Asked {
		t.Fatal("a quick answer is overlooked")
	}
}

// Nobody but the kernel answers here. So the answer it would give has to be the one that Answer gives.
func TestAnswer(t *testing.T) {
	client, server := pair(t)
	say(t, client, server, "x")
	say(t, server, client, "y")
	s := look(t, server)
	wire, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_TCP)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(wire)
	unix.SetsockoptTimeval(wire, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 3})
	client.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: time.Second, Interval: time.Second, Count: 3})
	var probe Segment
	for buf := make([]byte, 200); ; {
		n, _, err := unix.Recvfrom(wire, buf, 0)
		if err == unix.EINTR { // Go interrupts its own threads, and with a time limit the kernel does not begin again by itself
			continue
		} else if err != nil {
			t.Fatal("no probe was seen, or no answer to it: ", err)
		}
		got, ok := Parse(buf[:n])
		if ok && got.From == s.There && got.To == s.Here && probe.From.Port() == 0 {
			probe = got
			if s.Says(probe) {
				t.Fatalf("a probe says nothing new: %+v", probe)
			}
		} else if ok && got.From == s.Here && got.To == s.There && probe.From.Port() != 0 {
			mine, yes := s.Answer(probe)
			back, _ := Parse(finish(mine.Packet()))
			// Only the timestamps may differ: its clock has gone on, and it repeats the last one that came with something new.
			mine.Sent, back.Sent, mine.Saw, back.Saw = got.Sent, got.Sent, got.Saw, got.Saw
			if !yes || mine != got || back != got {
				t.Fatalf("the kernel answered %+v, and this %+v, which reads as %+v", got, mine, back)
			}
			return
		}
	}
}

func finish(p []byte) []byte { p[3] = byte(len(p)); return p } // as the kernel does

func TestSays(t *testing.T) {
	client, server := pair(t)
	s := look(t, server)
	q := Segment{From: s.There, To: s.Here, Seq: s.Expects, Ack: s.Next, Flags: ACK}
	if s.Says(q) {
		t.Error("an empty segment says something")
	}
	for name, change := range map[string]func(*Segment){
		"data": func(q *Segment) { q.Data = 1 }, "the end": func(q *Segment) { q.Flags |= FIN }, "a reset": func(q *Segment) { q.Flags = RST },
		"data after a gap": func(q *Segment) { q.Seq += 9; q.Data = 1 }, "data that it has, but the other side did not hear so": func(q *Segment) { q.Seq -= 5; q.Data = 5 },
	} {
		q := q
		change(&q)
		if _, answered := s.Answer(q); !s.Says(q) || answered {
			t.Errorf("%s is something that it has to hear", name)
		}
	}
	client.Close()
}

// What the other side has not confirmed must show, whether it was sent or waits for room.
func TestUnsaid(t *testing.T) {
	_, server := pair(t)
	server.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	n, _ := server.Write(make([]byte, 32<<20)) // the client reads nothing
	if s := look(t, server); s.Unsaid == 0 || s.Unsaid > n {
		t.Fatalf("of %d bytes that were written, %d are unconfirmed", n, s.Unsaid)
	}
}

// Resets have to reach a client that waits for an answer, and one that has data on its way to it.
func TestResets(t *testing.T) {
	client, server := pair(t)
	say(t, client, server, "question")
	if err := Send(look(t, server).Resets()...); err != nil {
		t.Fatal(err)
	}
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		t.Fatal("the client did not notice: ", err)
	}
}
