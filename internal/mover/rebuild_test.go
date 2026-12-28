package mover

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// After a move this host restarts, and the container's network is not there any more, as after docker compose down. So the way to the
// machine cannot be made again before the network is. Until then nobody may take the move for one that did not happen: the machine has
// all that there is.
func TestMovedForGood(t *testing.T) {
	if _, err := exec.LookPath("nft"); err != nil || os.Getuid() != 0 {
		t.Skip("needs nft and root")
	}
	ctx := t.Context()
	const setup = "link add virtax-try type dummy\naddr add 198.18.0.1/24 dev virtax-try\nlink set virtax-try up\n"
	if _, err := run.In(ctx, setup, "ip", "-batch", "-"); err != nil {
		t.Fatal(err)
	}
	defer run.Out(ctx, "ip", "link", "del", "virtax-try")
	keepsJournalsIn(t)
	v := newVirtax(t, map[string][]thing{"machine": {{ID: "mch_1", Phase: "running", Labels: map[string]string{"transplant": "themark"}}}})
	for _, step := range []string{"done", "commit"} {
		a := newAgent(t)
		a.says["status"] = wire.Status{Move: "themark", Running: true, Released: true}
		j := &journal{Boot: "the one before", Step: step, Machine: machine{ID: "mch_1", Name: "tried-1", Address: "198.18.0.2", Tunnel: "198.18.0.2:4789", Agent: a.at, Token: a.token, Mark: "themark"}}
		c := &j.Container
		c.ID, c.Name = strings.Repeat("e", 64), "tried"
		c.Links = []link{{Net: wire.Net{VNI: 0xeeeeee, Address: "198.19.0.2/24", MAC: "02:00:00:00:00:09"}, Veth: "vethtried", Bridge: "br-tried", BridgeMTU: 1500, Tunnel: "tptried", Network: "tried_default"}}
		clear := func() {
			run.Out(ctx, "ip", "link", "del", "tptried")
			run.Out(ctx, "ip", "link", "del", "br-tried")
			nft(ctx, c.noTables())
			run.Out(ctx, "nft", "delete", "table", "bridge", c.table())
		}
		clear()
		defer clear()
		if err := os.MkdirAll(c.dir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := j.write(); err != nil {
			t.Fatal(err)
		}
		// Older versions could leave this behind, and one that is cut off now leaves the second.
		for _, left := range []string{"", string(original), unfinished} {
			if left == string(original) && step != "done" {
				continue // then it is how a move looks that did not get that far
			}
			nft(ctx, c.noTables())
			if left != "" {
				if err := nft(ctx, "add table netdev "+c.table()+"\nadd chain netdev "+c.table()+" "+left+"\n"); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := Recover(ctx, c.dir(), t.Logf); err == nil {
					t.Errorf("%s, %q: there is no network, and nobody says so", step, left)
				}
				if who, err := j.owner(ctx); err != nil || who != moved {
					t.Errorf("%s, %q: %q has the connection, %v", step, left, who, err)
				}
			}
		}
		if len(v.there()["machine"]) != 1 {
			t.Fatalf("%s: the machine is gone. virtax was asked:\n%s", step, v.asked())
		}
		// The network is about to come back. All that is made on it now ends in the middle.
		if _, err := run.Out(ctx, "ip", "link", "add", "br-tried", "type", "bridge"); err != nil {
			t.Fatal(err)
		}
		if err := Recover(ctx, c.dir(), t.Logf); err == nil {
			t.Error(step, "this test shows nothing: the way is there")
		}
		if out, err := run.Out(ctx, "nft", "list", "table", "netdev", c.table()); err != nil || !strings.Contains(out, "chain "+unfinished) {
			t.Error(step, "this test shows nothing: the gate was not begun:", out, err)
		}
		if who, err := j.owner(ctx); err != nil || who != moved {
			t.Errorf("%s, half made: %q has the connection, %v", step, who, err)
		}
		// Now it is.
		if _, err := run.In(ctx, "addr add 198.19.0.1/24 dev br-tried\nlink set br-tried up\n", "ip", "-batch", "-"); err != nil {
			t.Fatal(err)
		}
		if err := Recover(ctx, c.dir(), t.Logf); err != nil {
			t.Error(step, err)
		}
		if who, err := c.holds(ctx); err != nil || who != moved {
			t.Errorf("%s: with the network back, the gate says %q, %v", step, who, err)
		}
		if _, err := os.Stat("/sys/class/net/br-tried/brif/tptried"); err != nil {
			t.Error(step, "the tunnel is not on the bridge:", err)
		}
	}
}

// After a restart virtax may take longer than Docker, and this host's default route is no way to the machine.
func TestNoWayYet(t *testing.T) {
	if _, err := exec.LookPath("nft"); err != nil || os.Getuid() != 0 {
		t.Skip("needs nft and root")
	}
	c := &container{ID: strings.Repeat("d", 64)}
	defer nft(t.Context(), c.noTables())
	err := c.buildGate(t.Context(), machine{Name: "tried-2", Address: "127.0.0.9", Tunnel: "127.0.0.9:4789"}, unfinished)
	if err == nil || !strings.Contains(err.Error(), "no way to machine tried-2") {
		t.Error("a tunnel to nowhere is made:", err)
	}
}
