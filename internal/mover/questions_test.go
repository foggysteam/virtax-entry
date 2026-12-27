package mover

import (
	"os"
	"strings"
	"testing"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// Nobody may ask for the copy's hardware address before it may speak. All else goes through to it, and afterwards that does too.
func TestNoQuestions(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	ctx := t.Context()
	// It has a hardware address of its own choice: systemd replaces a random one, and the kernel then forgets the neighbours.
	if _, err := run.In(ctx, "link add asks address 02:00:00:00:00:01 type dummy\naddr add 10.97.0.1/24 dev asks\nlink set asks arp on up\nneigh replace 10.97.0.3 lladdr 02:00:00:00:00:03 dev asks\n", "ip", "-batch", "-"); err != nil {
		t.Skip(err)
	}
	defer run.Out(ctx, "ip", "link", "del", "asks")
	c := container{ID: "00112233445566", Links: []link{{Net: wire.Net{Address: "10.97.0.2/24", VNI: 78}, Tunnel: "asks"}}}
	defer run.Out(ctx, "nft", "delete", "table", "netdev", c.table())
	// What gets as far as the device is counted by a chain behind the one under test.
	count := "add table netdev " + c.table() + "\nadd chain netdev " + c.table() + " seen { type filter hook egress device asks priority 10; }\nflush chain netdev " + c.table() + " seen\n" +
		"add rule netdev " + c.table() + " seen meta protocol arp counter comment \"question\"\nadd rule netdev " + c.table() + " seen meta protocol ip counter comment \"packet\"\n"
	seen := func(what, to string) bool {
		if err := nft(ctx, count); err != nil {
			t.Skip(err)
		}
		run.Out(ctx, "ip", "neigh", "flush", "to", "10.97.0.2", "dev", "asks") // or it still waits for the last answer, and does not ask
		run.Out(ctx, "ping", "-c", "1", "-W", "1", to)
		out, err := run.Out(ctx, "nft", "list", "chain", "netdev", c.table(), "seen")
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(out, "\n") {
			if strings.Contains(line, `comment "`+what+`"`) {
				return !strings.Contains(line, "packets 0 ")
			}
		}
		t.Fatal(out)
		return false
	}
	if !seen("question", "10.97.0.2") {
		t.Fatal("this test hears no question at all")
	}
	if err := nft(ctx, c.noQuestions("asks", 0)); err != nil {
		t.Fatal(err)
	}
	if seen("question", "10.97.0.2") {
		t.Error("a question gets through before the copy may speak")
	}
	if !seen("packet", "10.97.0.3") {
		t.Error("other packets are kept back too")
	}
	for range 2 { // a mover that takes over may do it once more
		if err := c.letAsk(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if !seen("question", "10.97.0.2") {
		t.Error("nobody may ask even afterwards")
	}
}
