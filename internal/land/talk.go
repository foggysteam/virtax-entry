package land

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/tcp"
	"transplant/internal/wire"
)

func (s *state) freezer() string { return filepath.Join("/sys/fs/cgroup", s.Cgroup, "cgroup.freeze") }

// frozen does something with each socket of the container, which stands still meanwhile, for some milliseconds: a program
// that used a socket just then would be told that it cannot.
func (a *agent) frozen(do func(pid, number string, fd int)) error {
	freezer := a.state.freezer()
	if was, err := os.ReadFile(freezer); err != nil {
		return err
	} else if strings.TrimSpace(string(was)) == "0" {
		if err := os.WriteFile(freezer, []byte("1"), 0); err != nil {
			return err
		}
		defer os.WriteFile(freezer, []byte("0"), 0)
	}
	for end := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		now, err := os.ReadFile(filepath.Join(filepath.Dir(freezer), "cgroup.events"))
		if err != nil {
			return err
		}
		if strings.Contains(string(now), "frozen 1") {
			break
		}
		if time.Now().After(end) {
			return errors.New("the container cannot be frozen")
		}
	}
	return a.sockets(do)
}

// sockets does something with each socket that a process of the container has open.
func (a *agent) sockets(do func(pid, number string, fd int)) error {
	pids, err := processes(a.state.Cgroup)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, pid := range pids {
		n, _ := strconv.Atoi(pid)
		process, err := unix.PidfdOpen(n, 0)
		if err != nil {
			continue
		}
		dir := filepath.Join("/proc", pid, "fd")
		list, _ := os.ReadDir(dir)
		for _, d := range list {
			to, err := os.Readlink(filepath.Join(dir, d.Name()))
			if err != nil || !strings.HasPrefix(to, "socket:") || seen[to] {
				continue
			}
			seen[to] = true
			number, _ := strconv.Atoi(d.Name())
			if fd, err := unix.PidfdGetfd(process, number, 0); err == nil {
				do(pid, d.Name(), fd)
				unix.Close(fd)
			}
		}
		unix.Close(process)
	}
	return nil
}

// own says whether an address is within this machine, so that both sides of a connection to it are here.
func (a *agent) own(ip netip.Addr) bool {
	return ip.IsLoopback() || slices.ContainsFunc(a.state.Nets, func(n wire.Net) bool {
		address, _, _ := strings.Cut(n.Address, "/")
		return address == ip.String()
	})
}

// connections reads how far each of the container's connections with the world has come.
func (a *agent) connections() (all []tcp.Connection, err error) {
	err = a.frozen(func(pid, number string, fd int) {
		c, err := tcp.Look(fd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "transplant: socket %s of process %s: %v\n", number, pid, err)
		} else if c != nil && !a.own(c.There.Addr()) {
			if c.Silent {
				c.Asked = slices.Contains(a.state.Waiting, wire.Ends{Here: c.Here, There: c.There})
			}
			all = append(all, *c)
		}
	})
	return all, err
}

// settle is for a container that is back at an earlier moment. What its connections have said since is not taken back at the
// other end, so only those can go on on which nothing was said. The program is told that the others are gone, as if the other
// end had reset them, and the old host tells the other end. now is how far they had come. If nobody knows, none goes on.
func (a *agent) settle(now []tcp.Connection) ([]tcp.Connection, error) {
	a.lookAround()
	then, err := a.connections()
	if err != nil {
		return nil, err
	}
	var on []tcp.Connection
	var ended []tcp.Segment
	for _, c := range then {
		if slices.ContainsFunc(now, c.Same) {
			on = append(on, c)
		} else {
			ended = append(ended, tcp.Segment{From: c.There, To: c.Here, Seq: c.Expects, Ack: c.Next, Flags: tcp.RST | tcp.ACK})
		}
	}
	return on, inside(func() error { return tcp.Send(ended...) })
}

// idle is what tells a container that has nothing to do from one that is only quiet.
func (a *agent) idle(context.Context) (*wire.Idle, error) {
	i := &wire.Idle{Quiet: math.MaxInt64, Direct: a.direct.count()}
	err := a.sockets(func(_, _ string, fd int) {
		info, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
		const listen = 10
		if err != nil || info.State == listen {
			return
		}
		i.Quiet = min(i.Quiet, time.Duration(min(info.Last_data_recv, info.Last_data_sent))*time.Millisecond)
		said, asked := (*tcp.Info)(info), false
		here, err1 := unix.Getsockname(fd)
		there, err2 := unix.Getpeername(fd)
		if err1 != nil || err2 != nil {
			return
		}
		ends := wire.Ends{Here: end(here), There: end(there)}
		if asked = said.Asked(); said.Silent() {
			asked = slices.Contains(a.state.Waiting, ends)
		}
		if asked && ends.There.IsValid() && !a.own(ends.There.Addr()) {
			i.Asked++
		}
	})
	if err != nil {
		return nil, err
	}
	stat, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", a.state.Cgroup, "cpu.stat"))
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(stat), "\n") {
		if n, ok := strings.CutPrefix(line, "usage_usec "); ok {
			us, _ := strconv.ParseInt(n, 10, 64)
			i.CPU = time.Duration(us) * time.Microsecond
		}
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/net/snmp", containerPID()))
	if err != nil {
		return nil, err
	}
	i.Events = events(string(raw))
	return i, nil
}

func end(s unix.Sockaddr) netip.AddrPort {
	switch s := s.(type) {
	case *unix.SockaddrInet4:
		return netip.AddrPortFrom(netip.AddrFrom4(s.Addr), uint16(s.Port))
	case *unix.SockaddrInet6:
		return netip.AddrPortFrom(netip.AddrFrom16(s.Addr).Unmap(), uint16(s.Port))
	}
	return netip.AddrPort{}
}

// events counts new connections and datagrams, out of /proc/net/snmp.
func events(snmp string) (n uint64) {
	names := map[string][]string{}
	for line := range strings.Lines(snmp) {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		head := names[f[0]]
		if head == nil {
			names[f[0]] = f
			continue
		}
		for i := 1; i < min(len(f), len(head)); i++ {
			switch f[0] + head[i] {
			case "Tcp:ActiveOpens", "Tcp:PassiveOpens", "Udp:InDatagrams", "Udp:OutDatagrams", "Udp:NoPorts":
				v, _ := strconv.ParseUint(f[i], 10, 64)
				n += v
			}
		}
	}
	return n
}
