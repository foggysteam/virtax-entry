package land

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// watch sees when the machine has come back from a point, as a fork or as itself.
//
// A fork wakes up in the middle of the original's life: same processes, same open connections, same tunnel. What it must
// never do is answer the original's clients. Two walls stand in its way before this code runs at all. One is in here: its
// tunnels speak only from the original's address. The other one is around the machine: virtax lets nothing out of it that goes to
// the old host's tunnel, by a rule of its own if that host is outside the cluster, and to a node of the cluster never.
// So this is not what keeps a fork quiet. It gives the fork a network of its own, so that it is of use.
func (a *agent) watch() {
	for range time.Tick(100 * time.Millisecond) {
		a.look()
	}
}

// look saves what lookAround found. A busy disk may take its time for that, so no client waits for it. If the power goes before it is
// done, the machine starts with an address that is not the one on its disk, and becomes a fork again.
func (a *agent) look() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lookAround()
	if a.unsaved {
		if err := a.save(); err != nil {
			fmt.Fprintln(os.Stderr, "transplant:", err)
		}
	}
}

func (a *agent) lookAround() {
	now := leap()
	by, before, tried := now-a.leapt, a.leapt, a.late
	a.leapt, a.late = now, 0
	s, own := a.state, ownAddress()
	if s == nil || !s.Released {
		return
	}
	if s.apart() {
		if own != "" && own != s.Machine { // a fork of a fork, or of one that left the old host. Its network fits any address
			if err := a.nowFork(own); err != nil {
				fmt.Fprintln(os.Stderr, "transplant:", err)
			}
			a.self.Store(&own)
		}
		return
	}
	if own != "" && own != s.Machine {
		if err := a.becomeFork(context.Background(), own); err != nil {
			fmt.Fprintln(os.Stderr, "transplant: this fork has no network:", err)
			a.unsaved = false // whoever made it reads there that it is of use, see mover.Fork
		} else {
			a.openPorts() // the point may be one of a moment when they were shut, see mover.Back
		}
		a.self.Store(&own)
	} else if by > 100*time.Millisecond && containerPID() > 0 {
		if tried > 0 && time.Now().Before(a.next) {
			a.leapt, a.late = before, tried
			return
		}
		if n, err := a.catchUp(by); err != nil {
			// Its processes may be waiting for the disk, and cannot be stopped for that moment. So it is tried again, but not for ever.
			fmt.Fprintln(os.Stderr, "transplant: connections may stand still for", by.Round(time.Second), "now:", err)
			if tried < 6 {
				a.leapt, a.late, a.next = before, tried+1, time.Now().Add(time.Duration(tried+1)*time.Second)
			}
		} else {
			fmt.Fprintf(os.Stderr, "transplant: this machine was away for %v. The timestamps of %d connections are ahead by as much\n", by.Round(time.Millisecond), n)
		}
	}
}

// sure sees to it that this machine knows who it is before it lets somebody in. A fork wakes up with the original's ports open, and
// ends all connections that it has when it notices that it is one. That must not hit its own first clients. Nor may they come in
// before its network is made anew, so it says who it is only after that.
func (a *agent) sure(to net.Addr) {
	at, ok := to.(*net.TCPAddr)
	if !ok {
		return
	}
	own := at.IP.String()
	if at.IP.IsLoopback() {
		own = ownAddress()
	}
	if self := a.self.Load(); self == nil || own == "" || own == *self {
		return
	}
	for ; own != *a.self.Load(); time.Sleep(time.Millisecond) {
		if a.mu.TryLock() { // whoever has it may be the one who makes the network, or may be waiting for the disk after that
			defer a.mu.Unlock()
			a.lookAround()
			return
		}
	}
}

func ownAddress() string {
	devices, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, d := range devices {
		if strings.HasPrefix(d.Name, "fk") {
			continue // the container's gateway is there, see ownNetwork
		}
		all, _ := d.Addrs()
		for _, x := range all {
			n, ok := x.(*net.IPNet)
			if ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !strings.HasPrefix(n.IP.String(), "169.254.") {
				return n.IP.String()
			}
		}
	}
	return ""
}

// becomeFork swaps each tunnel for a pair of interfaces that ends in this machine. The container keeps its addresses, new
// connections leave under the fork's own address, and the original's connections are reset when the fork tries to use them.
func (a *agent) becomeFork(ctx context.Context, own string) error {
	if err := a.nowFork(own); err != nil {
		return err
	}
	return a.forkNetwork(ctx)
}

// startFork lets the copy go its own way from the start. The original does not end, and goes on where it is.
func (a *agent) startFork(ctx context.Context, args wire.Which) error {
	if a.state == nil || a.state.Move != args.Move || a.state.Released {
		return errors.New("nothing to fork")
	}
	a.state.Released = true
	if err := a.becomeFork(ctx, a.state.Machine); err != nil {
		return err
	}
	if err := a.save(); err != nil {
		return err
	}
	a.settled(a.state.Prepare)
	a.openPorts()
	return nil
}

// nowFork leaves it to others to save that.
func (a *agent) nowFork(own string) error {
	a.state.Fork, a.state.Machine, a.unsaved = true, own, true
	a.direct.end(false, false)
	// It must not be able to speak to the original's agent, or to other forks.
	return os.WriteFile(at("token"), []byte(rand.Text()+rand.Text()), 0o600)
}

// forkNetwork begins again if one of its commands fails, as may happen in a machine that has just woken up on a busy host.
func (a *agent) forkNetwork(ctx context.Context) error {
	return a.another(func() (err error) {
		for range 5 {
			if err = a.ownNetwork(ctx); err == nil || ctx.Err() != nil {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		return err
	})
}

// another gives the container another network. Whoever is being connected by way of the old one begins again with the new one, and does not
// hold it up.
func (a *agent) another(network func() error) error {
	a.now().over()
	a.anew.Lock()
	defer a.anew.Unlock()
	a.network.Store(nil)
	return network()
}

func (a *agent) ownNetwork(ctx context.Context) error {
	s := a.state
	for i, n := range s.Nets {
		run.Out(ctx, "ip", "link", "del", fmt.Sprintf("fk%d", i)) // left from before the container started again
		run.Out(ctx, "ip", "-n", netns, "link", "del", n.Name)
	}
	// The original's neighbours are not the fork's. No way leads to them from here, and none shall.
	neighbours := ""
	for _, n := range s.Nets {
		if net, err := netip.ParsePrefix(n.Address); err == nil {
			neighbours += fmt.Sprintf("iifname \"fk*\" ip daddr %s reject; ", net.Masked())
		}
	}
	var outside, rules strings.Builder
	// This machine passes on what the container sends. Nobody on the machine's network may come in by that way: they would find the ports
	// that were never published. Who comes to a published one comes to this machine itself, which asks the container.
	rules.WriteString("  chain closed { type filter hook forward priority 0; oifname \"fk*\" iifname != \"fk*\" ct state != { established, related } drop; }\n")
	for i, n := range s.Nets {
		fmt.Fprintf(&outside, "link add fk%d mtu %d type veth peer name %s mtu %d netns %s\n", i, n.MTU, n.Name, n.MTU, netns)
		if n.GatewayMAC != "" {
			fmt.Fprintf(&outside, "link set fk%d address %s\n", i, n.GatewayMAC)
		}
		fmt.Fprintf(&outside, "link set fk%d up\n", i)
		if n.Gateway != "" {
			fmt.Fprintf(&outside, "addr add %s/32 dev fk%d\n", n.Gateway, i)
		}
		ip, _, _ := strings.Cut(n.Address, "/")
		fmt.Fprintf(&outside, "route replace %s/32 dev fk%d\n", ip, i)
		fmt.Fprintf(&rules, "  chain in%d { type filter hook forward priority 0; iifname \"fk%d\" meta l4proto tcp ct state invalid reject with tcp reset; %s }\n", i, i, neighbours)
		fmt.Fprintf(&rules, "  chain out%d { type nat hook postrouting priority 100; ip saddr %s oifname != \"fk%d\" masquerade; }\n", i, ip, i)
	}
	if _, err := run.In(ctx, outside.String(), "ip", "-batch", "-"); err != nil {
		return err
	}
	if _, err := run.In(ctx, addresses(s.Prepare), "ip", "-n", netns, "-batch", "-"); err != nil {
		return err
	}
	os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0)
	if _, err := run.In(ctx, "table inet fork\ndelete table inet fork\ntable inet fork {\n"+rules.String()+"}\n", "nft", "-f", "-"); err != nil {
		return err
	}
	// A connection this machine never saw begin is not picked up in the middle: that is what makes it invalid above.
	return os.WriteFile("/proc/sys/net/netfilter/nf_conntrack_tcp_loose", []byte("0"), 0)
}

// openPorts makes the container's published ports answer at the machine's own address too, as forks need, and its other
// ports within the machine, as vx machine tunnel needs.
func (a *agent) openPorts() error {
	if len(a.state.Nets) == 0 {
		return nil
	}
	ip, _, _ := strings.Cut(a.state.Nets[0].Address, "/")
	self := a.state.Machine
	a.self.Store(&self)
	a.direct.Lock()
	a.direct.shut = false
	a.direct.Unlock()
	var errs []error
	for _, port := range a.state.Ports {
		errs = append(errs, a.listen("", port, ip))
	}
	for _, port := range a.state.Private {
		errs = append(errs, a.listen("127.0.0.1", port, ip))
	}
	err := errors.Join(errs...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "transplant:", err)
	}
	return err
}

// oneNet lasts until the container gets another one.
type oneNet struct {
	context.Context
	over context.CancelFunc
}

func (a *agent) now() *oneNet {
	for {
		if n := a.network.Load(); n != nil {
			return n
		}
		ctx, over := context.WithCancel(context.Background())
		a.network.CompareAndSwap(nil, &oneNet{ctx, over})
	}
}

// patience is how long a client who came straight to this machine may wait for the program to take him. In a machine that has just woken up
// nothing may be in its memory yet, not even what the kernel needs for that, and on a busy server that can take seconds. Whoever is not there
// at all refuses at once.
var patience = 20 * time.Second

// connect takes a client that came straight to this machine to the container. dialling has room for as many as may be connected at once.
func (a *agent) connect(address string, dialling chan struct{}) (net.Conn, error) {
	end := time.Now().Add(patience)
	select {
	case dialling <- struct{}{}:
		defer func() { <-dialling }()
	case <-time.After(patience):
		return nil, errors.New("the program takes nobody, and too many wait for it")
	}
	for ; ; time.Sleep(time.Millisecond) {
		a.anew.RLock()
		n := a.now()
		soon, enough := context.WithDeadline(n, end)
		conn, err := dialInside(soon, address)
		enough()
		a.anew.RUnlock()
		if err == nil || n.Err() == nil {
			return conn, err
		}
	}
}

// dialInside connects from within the container's network namespace.
func dialInside(ctx context.Context, address string) (conn net.Conn, err error) {
	err = inside(func() (err error) {
		conn, err = new(net.Dialer).DialContext(ctx, "tcp4", address)
		return err
	})
	return conn, err
}

// inside does something within the container's network namespace. The thread that entered it is thrown away afterwards.
func inside(do func() error) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		ns, err := os.Open("/run/netns/" + netns)
		if err == nil {
			err = unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET)
			ns.Close()
		}
		if err == nil {
			err = do()
		}
		done <- err
	}()
	return <-done
}
