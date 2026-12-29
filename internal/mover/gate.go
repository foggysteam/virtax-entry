package mover

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/run"
)

// The gate decides which copy of the container can be heard. It is one nftables table on this host, and the kernel applies
// a change to it whole or not at all. While it is closed neither copy can send or receive a packet, so nobody outside can
// tell what happened, and either copy may still be the one that carries on. Opening it for the new copy is the only step
// of a move that cannot be taken back, and it is one step: there is no moment when both can be heard, and none at which a
// crash leaves the answer open.
//
// The owner is written down as an empty chain with its name. It cannot be read off the chains that drop packets, because
// those disappear with their network device.
type owner string

const (
	original owner = "original" // the gate exists, and only the new copy is shut out
	nobody   owner = "nobody"
	moved    owner = "moved"
	quiet    owner = "quiet" // the copy has it, but sleeps, or goes back to a point. What arrives for it waits here
)

// unfinished stands in the owner's place while the gate of a finished move is made again. Whoever finds it takes the gate for wiped.
const unfinished = "unfinished"

// left says that the original does not have the connection any more.
func (o owner) left() bool { return o == moved || o == quiet }

const innerMTU = 1400 // what fits into the tunnel on virtax's networks of 1450

func (c *container) table() string { return "transplant_" + c.short() }

func nft(ctx context.Context, script string) error {
	_, err := run.In(ctx, script, "nft", "-f", "-")
	return err
}

func (c *container) drop(which, device string, i int) string {
	return fmt.Sprintf(`add chain netdev %[1]s %[2]s_in_%[3]d { type filter hook ingress device "%[4]s" priority 0; policy drop; }
add chain netdev %[1]s %[2]s_out_%[3]d { type filter hook egress device "%[4]s" priority 0; policy drop; }
`, c.table(), which, i, device)
}

// holds says who can be heard now. Nothing means that no move is under way, or that the gate was wiped or is not whole: the journal
// knows which.
func (c *container) holds(ctx context.Context) (owner, error) {
	out, err := run.Out(ctx, "nft", "list", "tables", "netdev")
	if err != nil {
		return "", err
	}
	if !strings.Contains(out+"\n", " "+c.table()+"\n") {
		return "", nil
	}
	out, err = run.Out(ctx, "nft", "-t", "list", "table", "netdev", c.table())
	if err != nil {
		return "", err
	}
	for _, o := range []owner{original, nobody, moved, quiet} {
		if strings.Contains(out, "chain "+string(o)+" {") {
			return o, nil
		}
	}
	return "", nil
}

// buildGate makes the tunnels as further ports of the container's own bridges. Docker's rules lead there already, whatever
// they are. Each tunnel is shut before it is connected. The gate names who can be heard from its first moment on.
func (c *container) buildGate(ctx context.Context, x machine, who string) error {
	machine, port, err := net.SplitHostPort(x.Tunnel)
	if err != nil {
		return err
	}
	first, _ := strconv.Atoi(port)
	self, device, err := pathTo(ctx, machine)
	by, astray := "dev "+device, ""
	if x.near() && !strings.HasPrefix(device, "virtax") {
		// virtax has a way to a machine of this host only while that runs, and none before it runs itself. So the tunnel looks for the way
		// with each packet, and what would go anywhere else is dropped.
		self, by, err = x.Host, "", nil
		astray = fmt.Sprintf("add chain inet %[1]s astray { type filter hook output priority 0; }\nadd rule inet %[1]s astray oifname != \"virtax*\" ip daddr %[2]s udp dport %[3]d counter drop\n", c.table(), machine, first)
	}
	if err != nil {
		return err
	}
	var links strings.Builder
	script := fmt.Sprintf("add table netdev %[1]s\nadd chain netdev %[1]s %[2]s\n", c.table(), who)
	// Tunnel packets are taken from this one machine. A fork of it holds the same tunnel, and its walls keep it quiet: see speak
	// and copies. This is a third one where the machine has an address that a fork has not, and not one if it is its worker's.
	outside := fmt.Sprintf("add table inet %[1]s\nadd chain inet %[1]s input { type filter hook input priority -300; }\n", c.table()) + astray
	for i, l := range c.links() {
		// What is inside has a checksum of its own. Between virtual machines on one computer that is still unfinished on the way, and
		// then a virtax ingress node, which writes another address on the packet, would leave an outer checksum that is wrong.
		fmt.Fprintf(&links, "link add %s mtu %d type vxlan id %d local %s remote %s dstport %d srcport %d %d %s nolearning noudpcsum\n",
			l.Tunnel, l.BridgeMTU, l.VNI, self, machine, first, first, first+1, by)
		script += c.drop("new", l.Tunnel, i)
		outside += fmt.Sprintf("add rule inet %s input udp dport %d @th,96,24 %d ip saddr != %s counter drop\n", c.table(), first, l.VNI, machine)
	}
	if links.Len() > 0 {
		if _, err := run.In(ctx, links.String(), "ip", "-batch", "-"); err != nil {
			return err
		}
	}
	if err := nft(ctx, script+outside); err != nil {
		return err
	}
	links.Reset()
	for _, l := range c.links() {
		fmt.Fprintf(&links, "link set %s master %s up\n", l.Tunnel, l.Bridge)
		// A new port with a smaller size would shrink the whole bridge. Saying the size once more keeps it.
		fmt.Fprintf(&links, "link set %s mtu %d\n", l.Bridge, l.BridgeMTU)
	}
	_, err = run.In(ctx, links.String(), "ip", "-batch", "-")
	return err
}

// links are those whose network is there. docker compose down takes some away, and leaves others that it did not make.
func (c *container) links() iter.Seq2[int, link] {
	return func(yield func(int, link) bool) {
		for i, l := range c.Links {
			if _, err := net.InterfaceByName(l.Bridge); err == nil && !yield(i, l) {
				return
			}
		}
	}
}

// remembered is for how long this host knows who came.
const remembered = 24 * time.Hour

// remember notes who opens a connection to the copy by way of this host, and whom on the container's own networks the copy
// calls. Leave goes by that, because a look at who is connected right now misses all who only come for a moment. The entry
// 0.0.0.0 says since when. A kernel that cannot do this does without, and then somebody has to be sure. It may be repeated.
func (c *container) remember(ctx context.Context) {
	script := ""
	for _, set := range []string{"came", "called"} {
		script += fmt.Sprintf("add set netdev %[1]s %[2]s { type ipv4_addr; flags dynamic,timeout; timeout %[3]ds; size 65535; }\nadd element netdev %[1]s %[2]s { 0.0.0.0 }\n", c.table(), set, int(remembered.Seconds()))
	}
	for i, l := range c.links() {
		script += fmt.Sprintf(`add chain netdev %[1]s came_%[2]d { type filter hook egress device %[3]q priority -2; }
flush chain netdev %[1]s came_%[2]d
add rule netdev %[1]s came_%[2]d ip daddr %[4]s tcp flags & (syn | ack) == syn update @came { ip saddr }
`, c.table(), i, l.Tunnel, l.ip())
		if own, err := netip.ParsePrefix(l.Address); err == nil {
			script += fmt.Sprintf(`add chain netdev %[1]s called_%[2]d { type filter hook ingress device %[3]q priority 1; }
flush chain netdev %[1]s called_%[2]d
add rule netdev %[1]s called_%[2]d ip daddr %[4]s tcp flags & (syn | ack) == syn update @called { ip daddr }
add rule netdev %[1]s called_%[2]d ip daddr %[4]s meta l4proto udp update @called { ip daddr }
`, c.table(), i, l.Tunnel, own.Masked())
		}
	}
	nft(ctx, script)
}

// lately says who came by way of this host within some time, or was called on the container's networks, and how long ago.
func (c *container) lately(ctx context.Context, set string, within time.Duration) (map[string]time.Duration, error) {
	var said struct {
		Nftables []struct {
			Set struct {
				Elem []struct {
					Elem struct {
						Val     string
						Expires int
					}
				}
			}
		}
	}
	if err := run.JSON(ctx, &said, "nft", "-j", "list", "set", "netdev", c.table(), set); err != nil {
		return nil, fmt.Errorf("this host has not noted who came. Whoever is sure of that says --yes: %w", err)
	}
	found := map[string]time.Duration{}
	for _, n := range said.Nftables {
		for _, e := range n.Set.Elem {
			if ago := remembered - time.Duration(e.Elem.Expires)*time.Second; ago < within {
				found[e.Elem.Val] = ago
			}
		}
	}
	return found, nil
}

// waitingRoom is an address on the container's bridge that nobody has. What is sent by way of it stays in this host's queue.
func (l link) waitingRoom() string { return fmt.Sprintf("169.254.%d.%d", 1+l.VNI>>8%254, 1+l.VNI%254) }

// holdNew makes new connections wait outside while the existing ones go on. A connection that is only half open, or that
// the container has not accepted yet, cannot be carried over, and its client would find it reset. So those that have begun
// get the time to finish, and the first packet of any other waits in this host's queue, from where it goes to whoever has
// the container's address in the end.
func (c *container) holdNew(ctx context.Context) error {
	if err := c.patience(true); err != nil {
		return err
	}
	var links strings.Builder
	script := fmt.Sprintf("add chain inet %[1]s new { type filter hook prerouting priority -99; }\nadd chain inet %[1]s new_here { type route hook output priority -99; }\n", c.table())
	for i, l := range c.Links {
		fmt.Fprintf(&links, "route add %s/32 via %s dev %s onlink table %d\nrule add fwmark %d to %s/32 lookup %d priority 100\n", l.ip(), l.waitingRoom(), l.Bridge, l.VNI, l.VNI, l.ip(), l.VNI)
		for _, chain := range []string{"new", "new_here"} {
			script += fmt.Sprintf("add rule inet %s %s ip daddr %s tcp flags & (syn | ack) == syn meta mark set %d\n", c.table(), chain, l.ip(), l.VNI)
		}
		// What still gets past that is dropped, and sent again by TCP.
		script += fmt.Sprintf(`add chain netdev %[1]s old_new_%[2]d { type filter hook egress device "%[3]s" priority -1; }
add rule netdev %[1]s old_new_%[2]d tcp flags & (syn | ack) == syn drop
`, c.table(), i, l.Veth)
	}
	if _, err := run.In(ctx, links.String(), "ip", "-batch", "-"); err != nil {
		return err
	}
	c.takeUp(ctx, "tcp flags & (syn | ack) == syn") // before anything is dropped
	if err := nft(ctx, script); err != nil {
		return err
	}
	for began := time.Now(); time.Since(began) < time.Second; time.Sleep(500 * time.Microsecond) {
		half, unaccepted, _, err := c.connections()
		if err != nil {
			return err
		}
		if half+unaccepted == 0 || half == 0 && time.Since(began) > 300*time.Millisecond {
			break
		}
	}
	// The gate is about to close. From now on nobody learns the container's hardware address anew: see closeGate.
	script = ""
	for i, l := range c.Links {
		script += fmt.Sprintf("add chain netdev %[1]s old_quiet_%[2]d { type filter hook ingress device %[3]q priority -1; }\nadd rule netdev %[1]s old_quiet_%[2]d arp operation reply drop\n", c.table(), i, l.Veth)
	}
	return nft(ctx, script)
}

// takeUp makes packets of other containers on the same bridge wait with all others. They would go straight to the container's
// device, be dropped there, and be sent again by TCP later and later. So the bridge hands them to this host as if they were
// for it, and it sends them on by its routes. A kernel without nftables for bridges does without.
func (c *container) takeUp(ctx context.Context, which string) {
	script := fmt.Sprintf("add table bridge %[1]s\nadd chain bridge %[1]s neighbours { type filter hook prerouting priority -200; }\n", c.table())
	for _, l := range c.links() {
		bridge, err := net.InterfaceByName(l.Bridge)
		if err != nil {
			return
		}
		for _, is := range []string{"ip daddr " + l.ip() + " " + which, "arp operation request arp daddr ip " + l.ip()} {
			if which == "" || strings.HasPrefix(is, "ip") { // who asks for its hardware address has the answer from the watcher: see answerWho
				script += fmt.Sprintf("add rule bridge %s neighbours meta ibrname %q %s meta pkttype set host ether daddr set %s\n", c.table(), l.Bridge, is, bridge.HardwareAddr)
			}
		}
	}
	nft(ctx, script)
}

// letNewIn sends the new connections that waited to the container's hardware address, wherever that is by now. None may
// have waited, and it may be repeated.
func (c *container) letNewIn(ctx context.Context) {
	nft(ctx, fmt.Sprintf("flush chain inet %[1]s new\nflush chain inet %[1]s new_here\n", c.table()))
	nft(ctx, fmt.Sprintf("flush chain bridge %s neighbours\n", c.table()))
	for _, l := range c.Links {
		run.Out(ctx, "ip", "neigh", "replace", l.waitingRoom(), "lladdr", l.MAC, "dev", l.Bridge, "nud", "reachable")
		run.Out(ctx, "ip", "rule", "del", "priority", "100", "fwmark", fmt.Sprint(l.VNI), "lookup", fmt.Sprint(l.VNI))
		run.Out(ctx, "ip", "route", "flush", "table", fmt.Sprint(l.VNI))
		run.Out(ctx, "ip", "neigh", "del", l.waitingRoom(), "dev", l.Bridge)
	}
}

// neighbours is where the kernel's settings for hardware addresses are.
var neighbours = "/proc/sys/net/ipv4/neigh/"

// patience says how long this host asks for hardware addresses on the container's bridges before it gives up what waits for
// them: an hour, or as long as before. Other containers there may be waited for at the same time, so the last one sets it
// back. What was before is in a file that is gone after a restart of this host, like the setting.
func (c *container) patience(long bool) error {
	const noted = "/run/transplant"
	if err := os.MkdirAll(noted, 0o700); err != nil {
		return err
	}
	held, err := os.Open(noted)
	if err != nil {
		return err
	}
	defer held.Close()
	if err := unix.Flock(int(held.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	for _, l := range c.Links {
		setting, dir := neighbours+l.Bridge+"/mcast_solicit", filepath.Join(noted, l.Bridge)
		before, mine := filepath.Join(dir, "before"), filepath.Join(dir, c.short())
		if _, err := os.Stat(setting); long && errors.Is(err, os.ErrNotExist) {
			continue // that network is gone
		}
		if long {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			if _, err := os.Stat(before); err != nil {
				was, err := os.ReadFile(setting)
				if err != nil {
					return err
				}
				if err := os.WriteFile(before, was, 0o600); err != nil {
					return err
				}
			}
			if err := errors.Join(os.WriteFile(mine, nil, 0o600), os.WriteFile(setting, []byte("3600"), 0)); err != nil {
				return err
			}
			continue
		}
		os.Remove(mine)
		if waiting, _ := os.ReadDir(dir); len(waiting) != 1 {
			continue // nobody has waited, or somebody still does
		}
		was, err := os.ReadFile(before)
		if err != nil {
			return err
		}
		// The whole network may be gone by now, for example after docker compose down.
		if err := os.WriteFile(setting, was, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return nil
}

// forget makes this host forget the container's hardware address, so that what comes for it waits. The entry stays, and only its
// state goes back to what it was before the first question. If it were deleted, whoever waits on it at that moment would be told
// that there is no way to the container.
func (l link) forget() string {
	return fmt.Sprintf("neigh replace %s lladdr %s dev %s nud none\n", l.ip(), l.MAC, l.Bridge)
}

// closeGate silences the container. What arrives for it from now on waits in this host's queue for its hardware address,
// instead of being lost, for as long as the kernel keeps asking for that address. So this host forgets the address first.
func (c *container) closeGate(ctx context.Context) error {
	taken := make(chan struct{})
	go func() {
		c.takeUp(ctx, "")
		close(taken)
	}()
	c.settle(15 * time.Millisecond)
	<-taken
	script, links := "", strings.Builder{}
	for i, l := range c.Links {
		script += c.drop("old", l.Veth, i)
		links.WriteString(l.forget())
	}
	if _, err := run.In(ctx, links.String(), "ip", "-batch", "-"); err != nil {
		return err
	}
	return nft(ctx, script+fmt.Sprintf("delete chain netdev %[1]s original\nadd chain netdev %[1]s nobody\n", c.table()))
}

// commit is the point of no return.
func (c *container) commit(ctx context.Context) error {
	script := fmt.Sprintf("delete chain netdev %[1]s nobody\nadd chain netdev %[1]s moved\n", c.table())
	for i, l := range c.Links {
		script += fmt.Sprintf("delete chain netdev %[1]s new_in_%[2]d\ndelete chain netdev %[1]s new_out_%[2]d\n", c.table(), i)
		script += c.noQuestions(l.Tunnel, i)
		// From here on the copy may speak. Whether it ever did can matter: see neverSpoke.
		script += fmt.Sprintf("add chain netdev %[1]s heard_%[2]d { type filter hook ingress device %[3]q priority 0; }\nadd rule netdev %[1]s heard_%[2]d counter\n", c.table(), i, l.Tunnel)
	}
	return nft(ctx, script)
}

// noQuestions keeps back whoever asks for the copy's hardware address, until it has been told that it may speak. It would
// learn from the question where to send the answers that wait in it, and send them all at once into a tunnel that leads
// nowhere yet. They would be lost, and TCP sends them again only a second later.
func (c *container) noQuestions(device string, i int) string {
	return fmt.Sprintf("add chain netdev %[1]s new_arp_%[2]d { type filter hook egress device %[3]q priority 0; }\nadd rule netdev %[1]s new_arp_%[2]d meta protocol arp drop\n", c.table(), i, device)
}

// letAsk ends noQuestions. It may be repeated: adding before deleting makes it the same command whether a chain is there or not.
func (c *container) letAsk(ctx context.Context) error {
	script := fmt.Sprintf("add table netdev %s\n", c.table())
	for i := range c.Links {
		script += fmt.Sprintf("add chain netdev %[1]s new_arp_%[2]d\ndelete chain netdev %[1]s new_arp_%[2]d\n", c.table(), i)
	}
	return nft(ctx, script)
}

// hush silences the copy, and lets what arrives for it wait in this host's queue, as closeGate does with the original. What is
// new to it is also shown to whoever listens in the group.
func (c *container) hush(ctx context.Context) error {
	if who, err := c.holds(ctx); err != nil || who == quiet {
		return err
	} else if who == "" {
		return fmt.Errorf("this host's way to %s was wiped, as by a restart or by a firewall that was loaded anew. Run: transplant recover", c.Name)
	}
	if err := c.patience(true); err != nil {
		return err
	}
	// That it is quiet is written down with the first change, so that whoever finds it half done undoes it.
	script, links := fmt.Sprintf("delete chain netdev %[1]s moved\nadd chain netdev %[1]s quiet\n", c.table()), strings.Builder{}
	for i, l := range c.links() {
		// From here on nobody learns the container's hardware address anew, and then this host forgets it.
		script += c.unlearned(l.Tunnel, i)
		links.WriteString(l.forget())
	}
	if err := nftKnocks(ctx, script+c.knocks()); err != nil {
		return err
	}
	c.takeUp(ctx, "")
	if _, err := run.In(ctx, links.String(), "ip", "-batch", "-"); err != nil {
		return err
	}
	script = ""
	for i, l := range c.links() {
		script += c.drop("new", l.Tunnel, i)
	}
	return nft(ctx, script)
}

// noWay says that nobody can reach the container by way of this host, because none of its networks is there any more, nor its gate:
// somebody took the stack down, and this host has restarted since.
func (c *container) noWay(ctx context.Context) bool {
	for range c.links() {
		return false
	}
	who, err := c.holds(ctx)
	return err == nil && who == ""
}

// unlearned keeps this host from learning the copy's hardware address.
func (c *container) unlearned(device string, i int) string {
	return fmt.Sprintf("add chain netdev %[1]s new_quiet_%[2]d { type filter hook ingress device %[3]q priority -1; }\nadd rule netdev %[1]s new_quiet_%[2]d meta protocol arp drop\n", c.table(), i, device)
}

// knocks shows packets for the container to whoever listens in its group, and counts those that may say something. A bare
// confirmation does not: that is how somebody makes sure that the container is still there.
func (c *container) knocks() string {
	script := fmt.Sprintf("add table inet %[1]s\nadd chain inet %[1]s knocks { type filter hook postrouting priority 300; }\nflush chain inet %[1]s knocks\n", c.table())
	for _, l := range c.Links {
		script += fmt.Sprintf(`add rule inet %[1]s knocks ip daddr %[2]s log group %[3]d snaplen 128
add rule inet %[1]s knocks ip daddr %[2]s tcp flags & (fin | syn | rst | psh | ack | urg) == ack meta length <= 60 accept
add rule inet %[1]s knocks ip daddr %[2]s counter
`, c.table(), l.ip(), c.group())
	}
	return script
}

// nftKnocks is nft for a script with knocks in it. If the kernel cannot show the packets to anybody, nothing wakes the container by itself.
func nftKnocks(ctx context.Context, script string) error {
	if nft(ctx, script) == nil {
		return nil
	}
	return nft(ctx, regexp.MustCompile("(?m)^add rule inet .* log .*$").ReplaceAllString(script, ""))
}

// waitedFor says whether anything came for the container since it is quiet that may say something. If that cannot be told, it
// says yes.
func (c *container) waitedFor(ctx context.Context) bool {
	out, err := run.Out(ctx, "nft", "list", "chain", "inet", c.table(), "knocks")
	counts := strings.Count(out, "counter packets ")
	return err != nil || counts == 0 || counts != strings.Count(out, "counter packets 0 ")
}

// group is where the kernel shows packets for the container while it is quiet.
func (c *container) group() uint16 {
	if len(c.Links) == 0 {
		return 1
	}
	return uint16(1 + c.Links[0].VNI%65535)
}

// speakAgain undoes hush: the copy is heard again, and gets what waited.
func (c *container) speakAgain(ctx context.Context) error {
	if who, err := c.holds(ctx); err != nil || who != quiet {
		return err
	}
	// Adding before deleting makes it the same command whether a chain is there or not.
	script := fmt.Sprintf("delete chain netdev %[1]s quiet\nadd chain netdev %[1]s moved\nadd table inet %[1]s\nadd chain inet %[1]s knocks\ndelete chain inet %[1]s knocks\n", c.table())
	for i := range c.Links {
		for _, chain := range []string{"new_in", "new_out", "new_quiet"} {
			script += fmt.Sprintf("add chain netdev %[1]s %[2]s_%[3]d\ndelete chain netdev %[1]s %[2]s_%[3]d\n", c.table(), chain, i)
		}
	}
	if err := nft(ctx, script); err != nil {
		return err
	}
	return c.lead(ctx)
}

// heard says whether anything came from the copy since the commit. If that cannot be told, it says yes.
func (c *container) heard(ctx context.Context) bool {
	for i := range c.Links {
		out, err := run.Out(ctx, "nft", "list", "chain", "netdev", c.table(), fmt.Sprintf("heard_%d", i))
		if err != nil || !strings.Contains(out, "counter packets 0 ") {
			return true
		}
	}
	return false
}

// takeBack ends the ownership of a copy that never spoke, but does not give it to the original yet: undo does. The copy is shut out in
// the same moment, because its machine may start it at any time. If it was quicker than that, it keeps the connection, unless this is to be
// done anyway.
func (c *container) takeBack(ctx context.Context, anyway bool) error {
	shut, open := "", ""
	for i, l := range c.Links {
		shut += c.drop("new", l.Tunnel, i)
		open += fmt.Sprintf("delete chain netdev %[1]s new_in_%[2]d\ndelete chain netdev %[1]s new_out_%[2]d\n", c.table(), i)
	}
	const change = "delete chain netdev %[1]s %[2]s\nadd chain netdev %[1]s %[3]s\n"
	if err := nft(ctx, fmt.Sprintf(change, c.table(), moved, nobody)+shut); err != nil {
		return err
	}
	if anyway || !c.heard(ctx) {
		return nil
	}
	return errors.Join(errors.New("the copy has spoken after all, and goes on. Run: transplant recover"), nft(ctx, fmt.Sprintf(change, c.table(), nobody, moved)+open))
}

// newBridges finds the bridges of networks that were removed and made again under their old names, as docker compose down and
// up do. The container keeps its address, so that has to belong to the network still. A new bridge may have the old one's name, but
// the tunnel is not in it. again says that a tunnel is missing, and renamed that the journal does not know a bridge's name yet.
func (c *container) newBridges(ctx context.Context) (again, renamed bool, err error) {
	var errs []error
	for i := range c.Links {
		l := &c.Links[i]
		there := func() bool {
			_, err := os.Stat("/sys/class/net/" + l.Bridge + "/brif/" + l.Tunnel)
			return err == nil
		}
		if there() {
			continue
		}
		var network struct {
			ID      string `json:"Id"`
			Options map[string]string
			IPAM    struct{ Config []struct{ Subnet string } }
		}
		if err := engine(ctx, "GET", "/networks/"+l.Network, nil, &network); err != nil {
			if _, no := net.InterfaceByName(l.Bridge); no == nil { // Docker does not answer, and the bridge that was there is
				again = true
				continue
			}
			errs = append(errs, fmt.Errorf("its network %s: %w", l.Network, err))
			continue
		}
		at, _ := netip.ParseAddr(l.ip())
		if !slices.ContainsFunc(network.IPAM.Config, func(p struct{ Subnet string }) bool {
			subnet, err := netip.ParsePrefix(p.Subnet)
			return err == nil && subnet.Contains(at)
		}) {
			errs = append(errs, fmt.Errorf("its network %s was made again with other addresses, and its own is %s", l.Network, at))
			continue
		}
		was := l.Bridge
		if l.Bridge = network.Options["com.docker.network.bridge.name"]; l.Bridge == "" {
			l.Bridge = "br-" + network.ID[:12]
		}
		renamed = renamed || l.Bridge != was
		again = again || !there()
	}
	return again, renamed, errors.Join(errs...)
}

// rebuild makes the gate and the tunnels of a finished move again, after something on this host wiped them. That can fail, or be cut
// off, for example while there is no network that the container could be on. So who has the connection is written last, and until then
// the gate says that it is unfinished, and never that the original has it. If the copy sleeps, or is on its way back to a point and may
// not be heard yet, who is quiet: all is as after hush, and speakAgain opens the gate.
func (c *container) rebuild(ctx context.Context, x machine, who owner) error {
	for _, l := range c.Links {
		run.Out(ctx, "ip", "link", "del", l.Tunnel)
	}
	if err := nft(ctx, c.noTables()); err != nil {
		return err
	}
	if err := c.buildGate(ctx, x, unfinished); err != nil {
		return err
	}
	script, links := fmt.Sprintf("add table netdev %s\n", c.table()), strings.Builder{}
	there := 0
	for i, l := range c.links() {
		there++
		if _, err := net.InterfaceByName(l.Veth); err == nil {
			script += c.drop("old", l.Veth, i)
		}
		if who == quiet {
			script += c.unlearned(l.Tunnel, i)
			links.WriteString(l.forget())
		} else {
			script += fmt.Sprintf("delete chain netdev %[1]s new_in_%[2]d\ndelete chain netdev %[1]s new_out_%[2]d\n", c.table(), i)
		}
	}
	if there == 0 && len(c.Links) > 0 {
		return errors.New("none of its networks is there")
	}
	if who == quiet {
		script += c.knocks()
	}
	if err := nftKnocks(ctx, script); err != nil {
		return err
	}
	c.endOriginal(ctx)
	if who != quiet {
		if err := c.lead(ctx); err != nil {
			return err
		}
	} else {
		c.takeUp(ctx, "")
		if _, err := run.In(ctx, links.String(), "ip", "-batch", "-"); err != nil {
			return err
		}
		if err := c.patience(true); err != nil {
			return err
		}
	}
	c.remember(ctx)
	return nft(ctx, fmt.Sprintf("delete chain netdev %[1]s %[2]s\nadd chain netdev %[1]s %[3]s\n", c.table(), unfinished, who))
}

// noTables removes both tables. Adding before deleting makes it the same command whether they exist or not.
func (c *container) noTables() string {
	return fmt.Sprintf("add table netdev %[1]s\ndelete table netdev %[1]s\nadd table inet %[1]s\ndelete table inet %[1]s\n", c.table())
}

// lead sends the container's traffic into the tunnels and lets go what waited. It may be repeated.
func (c *container) lead(ctx context.Context) error {
	var fdb, links strings.Builder
	for _, l := range c.links() {
		fmt.Fprintf(&fdb, "fdb replace %s dev %s master static\n", l.MAC, l.Tunnel)
		// Clients outside learn from this that a packet of full size does not fit any more.
		fmt.Fprintf(&links, "route replace %s/32 dev %s mtu lock %d", l.ip(), l.Bridge, innerMTU)
		if l.Gateway != "" {
			fmt.Fprintf(&links, " src %s", l.Gateway)
		}
		fmt.Fprintf(&links, "\nneigh replace %s lladdr %s dev %s nud reachable\n", l.ip(), l.MAC, l.Bridge)
	}
	if _, err := run.In(ctx, fdb.String(), "bridge", "-batch", "-"); err != nil {
		return err
	}
	if _, err := run.In(ctx, links.String(), "ip", "-batch", "-"); err != nil {
		return err
	}
	if err := c.knock(); err != nil {
		return err
	}
	c.letNewIn(ctx)
	return c.patience(false)
}

// knock sends a packet through the tunnels. virtax lets a machine only answer, so without it a container that speaks first after the
// move, such as a client of somebody else, would not be heard. And a firewall on the way may let in only what answers something that
// went out in the last minutes. So the watcher repeats it. Its type is one that every kernel ignores.
//
// Then the bridge asks for the container's hardware address. It has no need to, but the container learns the bridge's from the question.
// docker compose down and up, and a restart of this host, give the bridge another one, and the container, which was not there, would go
// on sending its answers to the old one for up to a minute.
func (c *container) knock() error {
	const experimental = 0x88B5
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	for _, l := range c.links() {
		tunnel, err := net.InterfaceByName(l.Tunnel)
		if err != nil {
			return err
		}
		mac, err := net.ParseMAC(l.MAC)
		if err != nil {
			return err
		}
		to := unix.SockaddrLinklayer{Protocol: ntohs(experimental), Ifindex: tunnel.Index, Halen: 6}
		copy(to.Addr[:], mac)
		if err := unix.Sendto(fd, make([]byte, 46), 0, &to); err != nil {
			return fmt.Errorf("first packet through %s: %w", l.Tunnel, err)
		}
		to.Protocol = ntohs(unix.ETH_P_ARP)
		for _, q := range l.questions() {
			unix.Sendto(fd, q, 0, &to) // the next one comes in a few seconds
		}
	}
	return nil
}

// endOriginal is for later, when the gate may be gone, because somebody loaded another firewall. The original stays where it
// is, paused, but this host's kernel would still accept connections for it. So its device goes down for good. And if somebody
// starts it again, or gives its address to another container, that one gets a new device. So nothing else on these bridges may
// speak for the container that moved.
func (c *container) endOriginal(ctx context.Context) {
	for _, l := range c.Links {
		run.Out(ctx, "ip", "link", "set", l.Veth, "down") // gone, if this host or its Docker has restarted
	}
	rivals := fmt.Sprintf("add table bridge %[1]s\ndelete table bridge %[1]s\nadd table bridge %[1]s\nadd chain bridge %[1]s rivals { type filter hook prerouting priority -300; }\n", c.table())
	for _, l := range c.Links {
		for _, is := range []string{"ether saddr " + l.MAC, "ip saddr " + l.ip(), "arp saddr ip " + l.ip()} {
			rivals += fmt.Sprintf("add rule bridge %s rivals meta ibrname %q iifname != %q %s drop\n", c.table(), l.Bridge, l.Tunnel, is)
		}
	}
	nft(ctx, rivals) // a kernel without nftables for bridges does without
}

// reopen gives the connection back to the original: the tunnels go first, then the gate. It may be repeated, and it may
// find any part already gone.
func (c *container) reopen(ctx context.Context) error {
	for _, l := range c.Links {
		run.Out(ctx, "ip", "link", "del", l.Tunnel)
		run.Out(ctx, "ip", "route", "del", l.ip()+"/32", "dev", l.Bridge)
	}
	if err := nft(ctx, c.noTables()); err != nil {
		return err
	}
	for _, l := range c.Links {
		// The container is there and answers for its address itself. This only saves the first packets the question.
		run.Out(ctx, "ip", "neigh", "replace", l.ip(), "lladdr", l.MAC, "dev", l.Bridge, "nud", "reachable")
	}
	c.letNewIn(ctx)
	run.Out(ctx, "nft", "delete", "table", "bridge", c.table())
	return c.patience(false)
}
