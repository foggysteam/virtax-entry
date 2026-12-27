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
// never do is answer the original's clients. Walls stand in its way before this code runs at all: its tunnels speak only from
// the original's address, virtax drops what a machine sends to a host that did not write to it first, and the old host takes
// tunnel packets from one machine only.
// So this is not what keeps a fork quiet. It gives the fork a network of its own, so that it is of use.
func (a *agent) watch() {
	for range time.Tick(100 * time.Millisecond) {
		a.mu.Lock()
		a.lookAround()
		a.mu.Unlock()
	}
}

func (a *agent) lookAround() {
	now := leap()
	by := now - a.leapt
	a.leapt = now
	s, own := a.state, ownAddress()
	if s == nil || !s.Released {
		return
	}
	if s.Fork {
		if own != "" && own != s.Machine { // a fork of a fork. Its network fits any address
			if err := a.nowFork(own); err != nil {
				fmt.Fprintln(os.Stderr, "transplant:", err)
			}
		}
		return
	}
	if own != "" && own != s.Machine {
		if err := a.becomeFork(context.Background(), own); err != nil {
			fmt.Fprintln(os.Stderr, "transplant: this fork has no network:", err)
		}
	} else if by > 100*time.Millisecond && containerPID() > 0 {
		if n, err := a.catchUp(by); err != nil {
			fmt.Fprintln(os.Stderr, "transplant: connections may stand still for", by.Round(time.Second), "now:", err)
		} else {
			fmt.Fprintf(os.Stderr, "transplant: this machine was away for %v. The timestamps of %d connections are ahead by as much\n", by.Round(time.Millisecond), n)
		}
	}
}

func ownAddress() string {
	all, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, x := range all {
		n, ok := x.(*net.IPNet)
		if ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !strings.HasPrefix(n.IP.String(), "169.254.") {
			return n.IP.String()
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
	a.settled(a.state.Prepare)
	a.openPorts()
	return nil
}

func (a *agent) nowFork(own string) error {
	a.state.Fork, a.state.Machine = true, own
	// It must not be able to speak to the original's agent, or to other forks.
	if err := os.WriteFile(at("token"), []byte(rand.Text()+rand.Text()), 0o600); err != nil {
		return err
	}
	return a.save()
}

func (a *agent) forkNetwork(ctx context.Context) error {
	s := a.state
	for i := range s.Nets {
		run.Out(ctx, "ip", "link", "del", fmt.Sprintf("fk%d", i)) // left from before the container started again
	}
	// The original's neighbours are not the fork's. No way leads to them from here, and none shall.
	neighbours := ""
	for _, n := range s.Nets {
		if net, err := netip.ParsePrefix(n.Address); err == nil {
			neighbours += fmt.Sprintf("iifname \"fk*\" ip daddr %s reject; ", net.Masked())
		}
	}
	var outside, inside, rules strings.Builder
	for i, n := range s.Nets {
		fmt.Fprintf(&inside, "link del %s\n", n.Name)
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
	if _, err := run.In(ctx, inside.String(), "ip", "-n", netns, "-batch", "-"); err != nil {
		return err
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
func (a *agent) openPorts() {
	if len(a.state.Nets) == 0 {
		return
	}
	ip, _, _ := strings.Cut(a.state.Nets[0].Address, "/")
	listen := func(host string, port int) {
		if a.ports[port] != nil {
			return
		}
		l, err := net.Listen("tcp4", fmt.Sprintf("%s:%d", host, port))
		if err != nil {
			fmt.Fprintln(os.Stderr, "transplant:", err)
			return
		}
		a.ports[port] = l
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					to, err := dialInside(fmt.Sprintf("%s:%d", ip, port))
					if err != nil {
						conn.Close()
						return
					}
					copyBoth(conn, to)
				}()
			}
		}()
	}
	for _, port := range a.state.Ports {
		listen("", port)
	}
	for _, port := range a.state.Private {
		listen("127.0.0.1", port)
	}
}

// dialInside connects from within the container's network namespace.
func dialInside(address string) (conn net.Conn, err error) {
	err = inside(func() (err error) {
		conn, err = net.DialTimeout("tcp4", address, 3*time.Second)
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
