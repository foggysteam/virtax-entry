package land

import (
	"context"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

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
	a := &agent{state: &state{Prepare: p, Released: true, Left: true}}
	defer a.disconnect(ctx)
	defer run.Out(ctx, "nft", "delete", "table", "inet", "fork")
	if err := network(ctx, p, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.speak(ctx); err != nil {
		t.Fatal(err)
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
