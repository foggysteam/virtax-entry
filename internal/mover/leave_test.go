package mover

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// Whoever would lose the container is named as its owner knows it.
func TestWhoStillComes(t *testing.T) {
	c := &container{Names: map[string][]string{"shop": {"172.18.0.3"}, "demo-shop-1": {"172.18.0.3"}, "0a1b2c": {"172.18.0.3"}, "db": {"172.18.0.2"}}}
	c.Links = []link{{Net: wire.Net{Gateway: "172.18.0.1"}}}
	for ip, want := range map[string]string{"172.18.0.3": "demo-shop-1 (172.18.0.3)", "192.0.2.7": "192.0.2.7", "172.18.0.1": "this host (172.18.0.1)"} {
		if got := c.who(ip); got != want {
			t.Errorf("%s: %s", ip, got)
		}
	}
}

// Nothing that was published may end up where nobody reaches it, unless somebody is sure.
func TestUnreached(t *testing.T) {
	at := []binding{{}}
	door := thing{ID: "x"}
	for _, c := range []struct {
		opened map[string][]binding
		doors  map[int]thing
		says   string
	}{
		{map[string][]binding{"5432/tcp": at}, map[int]thing{5432: door}, ""},
		{map[string][]binding{"5432/tcp": at}, nil, "no address of its own yet"},
		{nil, nil, "no address of its own yet"},
		{nil, map[int]thing{5432: door}, ""},
		{map[string][]binding{"5432/tcp": at, "8008/tcp": at}, map[int]thing{5432: door}, "port 8008"},
		{map[string][]binding{"53/tcp": at, "53/udp": at}, map[int]thing{53: door}, "port 53/udp"},
	} {
		err := (&container{Name: "x", Opened: c.opened}).unreached(c.doors)
		if (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
			t.Errorf("%v with %v: %v", c.opened, c.doors, err)
		}
	}
}

// This host remembers who came for a moment only, and whom the container called on its own network. The rest is not its matter.
func TestLately(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	ctx := t.Context()
	const other = "lately-test"
	run.Out(ctx, "ip", "netns", "del", other)
	if _, err := run.In(ctx, "netns add "+other+"\nlink add lately type veth peer name eth0 netns "+other+"\naddr add 10.95.0.1/24 dev lately\nlink set lately up\n", "ip", "-batch", "-"); err != nil {
		t.Skip(err)
	}
	defer run.Out(context.Background(), "ip", "netns", "del", other)
	if _, err := run.In(ctx, "addr add 10.95.0.2/24 dev eth0\nlink set eth0 up\nlink set lo up\n", "ip", "-n", other, "-batch", "-"); err != nil {
		t.Fatal(err)
	}
	c := &container{ID: "fedcba9876543210", Links: []link{{Net: wire.Net{Address: "10.95.0.2/24"}, Bridge: "lately", Tunnel: "lately"}}}
	if err := nft(ctx, fmt.Sprintf("add table netdev %s\n", c.table())); err != nil {
		t.Skip(err)
	}
	defer nft(context.Background(), c.noTables())
	c.remember(ctx)
	came := func(set string) map[string]time.Duration {
		all, err := c.lately(ctx, set, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, since := all["0.0.0.0"]; !since {
			t.Fatal("it does not say since when: ", all)
		}
		delete(all, "0.0.0.0")
		return all
	}
	if all := came("came"); len(all) > 0 {
		t.Fatal("nobody has come yet: ", all)
	}
	if c, err := net.DialTimeout("tcp4", "10.95.0.2:7", 2*time.Second); err == nil {
		c.Close()
	}
	if all := came("came"); len(all) != 1 || all["10.95.0.1"] > 5*time.Second {
		t.Fatal("somebody came: ", all)
	}
	if all := came("called"); len(all) > 0 {
		t.Fatal("it has called nobody: ", all)
	}
	run.Out(ctx, "ip", "netns", "exec", other, "bash", "-c", "exec 3<>/dev/tcp/10.95.0.1/7")
	if all := came("called"); len(all) != 1 || all["10.95.0.1"] > 5*time.Second {
		t.Fatal("it called somebody: ", all)
	}
	time.Sleep(1100 * time.Millisecond)
	if all, err := c.lately(ctx, "came", time.Second); err != nil || len(all) > 0 {
		t.Fatal("that is longer ago: ", all, err)
	}
}
