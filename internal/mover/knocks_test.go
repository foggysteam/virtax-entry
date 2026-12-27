package mover

import (
	"net/netip"
	"os"
	"testing"

	"transplant/internal/run"
	"transplant/internal/tcp"
	"transplant/internal/wire"
)

// Who only makes sure that a sleeping container is there must not be taken for somebody who wants something from it.
func TestKnocks(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	ctx := t.Context()
	if _, err := run.In(ctx, "link add knocks type dummy\naddr add 10.98.0.1/24 dev knocks\nlink set knocks up\nneigh replace 10.98.0.2 lladdr 02:00:00:00:00:02 dev knocks\n", "ip", "-batch", "-"); err != nil {
		t.Skip(err)
	}
	defer run.Out(ctx, "ip", "link", "del", "knocks")
	c := container{ID: "0123456789abcdef", Links: []link{{Net: wire.Net{Address: "10.98.0.2/24", VNI: 77}}}}
	defer run.Out(ctx, "nft", "delete", "table", "inet", c.table())
	from, to := netip.MustParseAddrPort("10.98.0.1:40000"), netip.MustParseAddrPort("10.98.0.2:5432")
	for _, x := range []struct {
		what string
		sent tcp.Segment
		yes  bool
	}{
		{"nothing", tcp.Segment{}, false},
		{"a probe", tcp.Segment{Flags: tcp.ACK}, false},
		{"a probe with a time", tcp.Segment{Flags: tcp.ACK, Stamped: true}, false},
		{"a question", tcp.Segment{Flags: tcp.ACK | tcp.PSH}, true},
		{"a new client", tcp.Segment{Flags: tcp.SYN}, true},
		{"the end", tcp.Segment{Flags: tcp.ACK | tcp.FIN}, true},
		{"an end that is an error", tcp.Segment{Flags: tcp.RST}, true},
	} {
		if err := nft(ctx, c.knocks()); err != nil {
			t.Skip(err)
		}
		if x.sent.From, x.sent.To = from, to; x.sent.Flags != 0 {
			if err := tcp.Send(x.sent); err != nil {
				t.Fatal(err)
			}
		}
		if got := c.waitedFor(ctx); got != x.yes {
			out, _ := run.Out(ctx, "nft", "list", "table", "inet", c.table())
			t.Errorf("%s: somebody waits for it: %v\n%s", x.what, got, out)
		}
	}
	if (&container{ID: "fedcba9876543210"}).waitedFor(ctx) == false {
		t.Error("what cannot be told has to count as somebody")
	}
}
