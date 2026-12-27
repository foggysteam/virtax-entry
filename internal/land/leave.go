package land

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// direct are the clients that come straight to this machine, and not by way of the old host. The gate there does not hold
// them, so when nobody may be answered, this has to keep them out.
type direct struct {
	sync.Mutex
	open map[*net.TCPConn]bool
	shut bool
}

func (d *direct) enter(c *net.TCPConn) bool {
	d.Lock()
	defer d.Unlock()
	if d.shut {
		return false
	}
	if d.open == nil {
		d.open = map[*net.TCPConn]bool{}
	}
	d.open[c] = true
	return true
}

func (d *direct) exit(c *net.TCPConn) {
	d.Lock()
	defer d.Unlock()
	delete(d.open, c)
}

func (d *direct) count() int {
	d.Lock()
	defer d.Unlock()
	return len(d.open)
}

// end ends all their connections. They are told so, unless this is a fork: then they are the original's clients, who must not
// hear from it. shut keeps new ones out as well.
func (d *direct) end(tell, shut bool) {
	d.Lock()
	defer d.Unlock()
	d.shut = shut
	for c := range d.open {
		c.SetLinger(0) // a reset, and not an orderly end after all that was still to be said
		if raw, err := c.SyscallConn(); err == nil && !tell {
			raw.Control(func(fd uintptr) { unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_REPAIR, unix.TCP_REPAIR_ON) })
		}
		c.Close()
	}
	clear(d.open)
}

// openAlso makes these ports of the container answer at the machine's own address, besides those that it published.
func (a *agent) openAlso(ports []int) error {
	more := slices.DeleteFunc(slices.Clone(ports), func(p int) bool { return slices.Contains(a.state.Ports, p) })
	if len(more) > 0 {
		a.state.Ports = append(slices.Clone(a.state.Ports), more...)
		a.state.Private = slices.DeleteFunc(slices.Clone(a.state.Private), func(p int) bool { return slices.Contains(more, p) })
		if err := a.save(); err != nil {
			return err
		}
		for _, p := range more { // it may listen within the machine only
			if l := a.ports[p]; l != nil {
				l.Close()
				delete(a.ports, p)
			}
		}
	}
	a.openPorts()
	return nil
}

// clients says by which way those come who are connected now.
func (a *agent) clients() (*wire.Clients, error) {
	c := &wire.Clients{Old: map[string]int{}, New: a.direct.count()}
	for _, table := range []string{"tcp", "tcp6"} {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/net/%s", containerPID(), table))
		if errors.Is(err, os.ErrNotExist) && table == "tcp6" {
			continue
		} else if err != nil {
			return nil, err
		}
		for _, ip := range talking(string(raw)) {
			if !a.own(ip) {
				c.Old[ip.String()]++
			}
		}
	}
	return c, nil
}

// talking reads who is at the other end of the connections in /proc/net/tcp, those included that the program has not
// accepted yet. It leaves out what waits for nothing but its own end.
func talking(table string) (who []netip.Addr) {
	states := []string{"01", "02", "03", "04", "08", "09"} // established, being made, and with something still to be sent
	for line := range strings.Lines(table) {
		f := strings.Fields(line)
		if len(f) < 4 || !slices.Contains(states, f[3]) {
			continue
		}
		address, _, _ := strings.Cut(f[2], ":")
		raw, err := hex.DecodeString(address)
		if err != nil || len(raw)%4 != 0 {
			continue
		}
		for i := 0; i < len(raw); i += 4 { // each group of four bytes is a number, written as this processor has it
			slices.Reverse(raw[i : i+4])
		}
		if ip, ok := netip.AddrFromSlice(raw); ok {
			who = append(who, ip.Unmap())
		}
	}
	return who
}

// leave gives the container a network of its own in this machine, as a fork has it from the start. From then on it needs the
// old host for nothing, and nobody reaches it by way of that. Connections that came that way end, and the program is told so.
// Those that came straight to this machine go on. The mover asks again when it is not sure.
func (a *agent) leave(ctx context.Context) error {
	s := a.state
	if s == nil || !s.Released || s.Fork {
		return errors.New("no container here belongs to that host")
	}
	if !s.Left {
		s.Left = true
		if err := a.save(); err != nil {
			s.Left = false
			return err
		}
	}
	if containerPID() > 0 {
		if _, err := a.settle(nil); err != nil {
			fmt.Fprintln(os.Stderr, "transplant: the program finds out by itself that its connections by way of the old host are over:", err)
		}
	}
	if err := a.forkNetwork(ctx); err != nil {
		return err
	}
	run.Out(ctx, "nft", "delete", "table", "inet", "wall") // no tunnel, no wall
	return nil
}

// apart says whether the container has a network of its own in this machine, and no tunnel to the old host.
func (s *state) apart() bool { return s.Fork || s.Left }

// listen makes one port of the container answer here.
func (a *agent) listen(host string, port int, ip string) {
	if a.ports[port] != nil {
		return
	}
	l, err := net.Listen("tcp4", net.JoinHostPort(host, strconv.Itoa(port)))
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
			c := conn.(*net.TCPConn)
			if !a.direct.enter(c) {
				c.SetLinger(0)
				c.Close()
				continue
			}
			go func() {
				defer a.direct.exit(c)
				to, err := dialInside(fmt.Sprintf("%s:%d", ip, port))
				if err != nil {
					c.Close()
					return
				}
				copyBoth(c, to)
			}()
		}
	}()
}

// shutPorts keeps out those who come straight to this machine, and ends their connections.
func (a *agent) shutPorts() {
	for port, l := range a.ports {
		l.Close()
		delete(a.ports, port)
	}
	a.direct.end(true, true)
}
