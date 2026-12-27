package land

import (
	"bufio"
	"io"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// Somebody comes to a fork before it has noticed that it is one. That connection has to last.
func TestFirstClientOfAFork(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	own := ownAddress()
	if own == "" {
		t.Skip("needs an address")
	}
	defer func(was string) { base = was }(base)
	base = t.TempDir()
	if _, err := run.In(t.Context(), "netns add "+netns+"\n", "ip", "-batch", "-"); err != nil {
		t.Fatal(err)
	}
	defer run.Out(t.Context(), "ip", "netns", "del", netns)
	if _, err := run.Out(t.Context(), "ip", "-n", netns, "link", "set", "lo", "up"); err != nil {
		t.Fatal(err)
	}
	var program net.Listener
	if err := inside(func() (err error) { program, err = net.Listen("tcp4", "127.0.0.1:0"); return err }); err != nil {
		t.Fatal(err)
	}
	defer program.Close()
	go everyone(program, func(c net.Conn) { go io.Copy(c, c) })
	port := program.Addr().(*net.TCPAddr).Port

	a := &agent{ports: map[int]net.Listener{}, state: &state{Released: true, Left: true, Prepare: wire.Prepare{Machine: "192.0.2.9", Ports: []int{port},
		Nets: []wire.Net{{Name: "eth0", Address: "127.0.0.1/8"}}}}}
	if err := a.openPorts(); err != nil {
		t.Fatal(err)
	}
	defer a.shutPorts()
	client, err := net.Dial("tcp4", net.JoinHostPort(own, strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(10 * time.Second))
	answers := bufio.NewReader(client)
	for _, when := range []string{"first", "after it looked around"} {
		if _, err := client.Write([]byte(when + "\n")); err != nil {
			t.Fatal(when, err)
		}
		if got, err := answers.ReadString('\n'); err != nil || got != when+"\n" {
			t.Fatalf("%s: %q %v", when, got, err)
		}
		a.mu.Lock()
		a.lookAround()
		if !a.state.Fork || a.state.Machine != own {
			t.Error("it does not know that it is a fork")
		}
		a.mu.Unlock()
	}
}
