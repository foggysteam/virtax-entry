package land

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// Until it is released the copy must not be heard, even if the old host's gate is gone. Afterwards it must.
func TestMuteUntilReleased(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	ctx := context.Background()
	var routes []struct{ Gateway string }
	if err := run.JSON(ctx, &routes, "ip", "-j", "route", "show", "default"); err != nil || len(routes) == 0 {
		t.Skip("no other host here: ", err)
	}
	var way []struct{ Prefsrc string }
	if err := run.JSON(ctx, &way, "ip", "-j", "route", "get", routes[0].Gateway); err != nil || len(way) == 0 {
		t.Fatal(err)
	}
	p := wire.Prepare{OldHost: routes[0].Gateway, Machine: way[0].Prefsrc, Tunnel: 4790, Nets: []wire.Net{{Name: "eth0", MAC: "02:00:00:00:00:02", MTU: 1400, Address: "10.99.0.2/24", Gateway: "10.99.0.1", GatewayMAC: "02:00:00:00:00:01", VNI: 77}}}
	a := &agent{state: &state{Prepare: p}}
	defer a.disconnect(ctx)
	defer run.Out(ctx, "nft", "delete", "table", "inet", "wall")
	if err := network(ctx, p, nil); err != nil {
		t.Fatal(err)
	}
	if out, err := run.Out(ctx, "nft", "list", "chain", "inet", "wall", "in"); err != nil || !strings.Contains(out, "ip saddr != "+p.OldHost+" drop") {
		t.Error("anybody could send something into the tunnel before the copy is released:", out, err)
	}
	said := func() (sent int) {
		// To a neighbour, which it has to ask for first, and to somebody behind the gateway.
		for _, to := range []string{"10.99.0.3", "192.0.2.1"} {
			run.Out(ctx, "ip", "netns", "exec", netns, "ping", "-c", "1", "-W", "1", to)
		}
		time.Sleep(100 * time.Millisecond)
		var links []struct {
			Stats struct{ TX struct{ Packets int } } `json:"stats64"`
		}
		if err := run.JSON(ctx, &links, "ip", "-n", netns, "-s", "-j", "link", "show", "eth0"); err != nil || len(links) != 1 {
			t.Fatal(err)
		}
		return links[0].Stats.TX.Packets
	}
	if n := said(); n != 0 {
		t.Fatalf("it said %d packets before it was released", n)
	}
	for range 2 { // it may be asked again
		if err := a.speak(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if said() == 0 {
		t.Fatal("it says nothing after it was released")
	}
	held := func() bool {
		out, err := run.Out(ctx, "nft", "list", "table", "inet", "wall")
		if err != nil {
			t.Fatal(err)
		}
		return !strings.Contains(out, "counter packets 0 ")
	}
	if held() {
		t.Fatal("its own packets are held back")
	}
	a.state.Machine = "192.0.2.9" // as in a fork: this is not the address that the tunnel belongs to
	if err := a.speak(ctx); err != nil {
		t.Fatal(err)
	}
	if said(); !held() {
		t.Fatal("a fork speaks for the original")
	}
}

// The copy was made, and then the machine started again. What is left of it are files, and the original has everything.
func TestNoReleaseWithoutItsMemory(t *testing.T) {
	a := &agent{left: &state{Prepare: wire.Prepare{Move: "m"}}}
	if err := a.release(t.Context(), wire.Which{Move: "m"}); err == nil || a.state != nil {
		t.Errorf("released: %v, %v", err, a.state)
	}
}
