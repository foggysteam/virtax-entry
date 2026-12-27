package land

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// A listening socket, one to 192.0.2.7, one that waits for nothing but its end, and one of IPv6 to the same 192.0.2.7.
const connected = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:1B58 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0
   1: 020011AC:1B58 070200C0:C350 01 00000000:00000000 00:00000000 00000000     0        0 2 1 0 20 4 30 10 -1
   2: 020011AC:1B58 080200C0:C351 06 00000000:00000000 03:00001773 00000000     0        0 0 3 0
   3: 0000000000000000FFFF0000020011AC:1B58 0000000000000000FFFF0000070200C0:C352 08 00000000:00000000 00:00000000 00000000     0        0 3 1 0 20 4 30 10 -1
`

func TestTalking(t *testing.T) {
	if who := talking(connected); len(who) != 2 || who[0].String() != "192.0.2.7" || who[1] != who[0] {
		t.Fatal(who)
	}
}

// Whoever comes straight to the machine is told when it is over, unless this is a fork.
func TestDirectClients(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var d direct
	come := func() (client net.Conn, entered bool) {
		client, err := net.Dial("tcp4", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		server, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		return client, d.enter(server.(*net.TCPConn))
	}
	client, in := come()
	if !in || d.count() != 1 {
		t.Fatal("it was not let in")
	}
	d.end(true, true)
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil || err == io.EOF || !strings.Contains(err.Error(), "reset") {
		t.Fatal("it was not told: ", err)
	}
	if _, in := come(); in || d.count() != 0 {
		t.Fatal("somebody was let in although it is shut")
	}
	if _, err := run.Out(t.Context(), "nft", "list", "tables"); err != nil {
		t.Skip("needs root")
	}
	d.end(true, false)
	client, _ = come()
	d.end(false, false)
	client.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err := client.Read(make([]byte, 1)); err == nil || !os.IsTimeout(err) {
		t.Fatal("a fork was heard by a client of the original: ", err)
	}
}

// The tunnel gives way to a network of its own, and doing it again changes nothing.
func TestLeavesTheTunnel(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	ctx := context.Background()
	var routes []struct{ Gateway string }
	if err := run.JSON(ctx, &routes, "ip", "-j", "route", "show", "default"); err != nil || len(routes) == 0 {
		t.Skip("no other host here: ", err)
	}
	p := wire.Prepare{OldHost: routes[0].Gateway, Machine: "192.0.2.9", Tunnel: 4791, Nets: []wire.Net{{Name: "eth0", MAC: "02:00:00:00:00:02", MTU: 1400, Address: "10.96.0.2/24", Gateway: "10.96.0.1", GatewayMAC: "02:00:00:00:00:01", VNI: 78,
		Routes: []wire.Route{{To: "default", Via: "10.96.0.1"}}}}}
	defer func(was string) { base = was }(base)
	base = t.TempDir()
	a := &agent{state: &state{Prepare: p, Released: true, Left: true}}
	defer a.disconnect(ctx)
	defer run.Out(ctx, "nft", "delete", "table", "inet", "fork")
	if err := network(ctx, p, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.speak(ctx); err != nil {
		t.Fatal(err)
	}
	if out, err := run.Out(ctx, "ip", "-n", netns, "-d", "-j", "link", "show", "eth0"); err != nil || !strings.Contains(out, `"remote":"`+p.OldHost) || !strings.Contains(out, `"udp_csum":false`) {
		t.Fatal("a virtax ingress node would spoil the checksum of the tunnel: ", out, err)
	}
	for range 2 {
		if err := a.leave(ctx); err != nil {
			t.Fatal(err)
		}
		if out, err := run.Out(ctx, "ip", "-n", netns, "-d", "link", "show", "eth0"); err != nil || !strings.Contains(out, "veth") || strings.Contains(out, "vxlan") {
			t.Fatal(out, err)
		}
		if out, err := run.Out(ctx, "ping", "-c", "1", "-W", "2", "10.96.0.2"); err != nil {
			t.Fatal("this machine does not reach it: ", out, err)
		}
		if _, err := run.Out(ctx, "nft", "list", "table", "inet", "wall"); err == nil {
			t.Fatal("the wall of the tunnel is still there")
		}
	}
}

// That a connection cannot be accepted keeps out nobody who comes later.
func TestEveryone(t *testing.T) {
	l := &failing{errs: []error{unix.EMFILE, unix.ECONNABORTED, nil, unix.EMFILE, nil, net.ErrClosed}}
	came := 0
	everyone(l, func(net.Conn) { came++ })
	if came != 2 || len(l.errs) > 0 {
		t.Fatal(came, l.errs)
	}
}

type failing struct {
	net.Listener
	errs []error
}

func (l *failing) Accept() (net.Conn, error) {
	err := l.errs[0]
	l.errs = l.errs[1:]
	return nil, err
}

// What was cut off on one side does not look finished on the other.
func TestCopyBoth(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	pair := func() (*net.TCPConn, *net.TCPConn) {
		a, err := net.Dial("tcp4", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		b, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		return a.(*net.TCPConn), b.(*net.TCPConn)
	}
	for _, cut := range []bool{false, true} {
		client, here := pair()
		there, program := pair()
		go copyBoth(here, there)
		client.Write([]byte("half"))
		half := make([]byte, 4)
		if _, err := io.ReadFull(program, half); err != nil {
			t.Fatal(err)
		}
		if cut {
			client.SetLinger(0)
		}
		client.Close()
		program.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := program.Read(half); cut != errors.Is(err, unix.ECONNRESET) || !cut && err != io.EOF {
			t.Errorf("cut off: %v, and the program reads: %v", cut, err)
		}
		program.Close()
	}
}

// A port that was only opened is shut again, and one that was published goes on answering.
func TestClosesAgain(t *testing.T) {
	defer func(was string) { base = was }(base)
	base = t.TempDir()
	a := &agent{state: &state{Prepare: wire.Prepare{Ports: []int{80}, Private: []int{8080}}}, ports: map[int]net.Listener{}}
	if err := a.openAlso([]int{80, 8080, 9090}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a.state.Ports, []int{80, 8080, 9090}) || len(a.state.Private) > 0 {
		t.Fatal(a.state.Ports, a.state.Private)
	}
	if err := a.closeAgain([]int{80, 8080}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a.state.Ports, []int{80, 9090}) || !slices.Equal(a.state.Private, []int{8080}) || !slices.Equal(a.state.Also, []int{9090}) {
		t.Fatal(a.state.Ports, a.state.Private, a.state.Also)
	}
}
