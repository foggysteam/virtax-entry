package mover

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/mirror"
	"transplant/internal/run"
	"transplant/internal/wire"
)

// The machine is an ordinary virtax machine, with virtax's own kernel and init. Only its disk is prepared: Ubuntu with runc,
// the patched CRIU and this program.
const (
	baseImage = "docker.io/library/ubuntu:26.04"
	packages  = "runc iproute2 nftables ca-certificates"
)

type machine struct {
	ID      string
	Name    string
	Address string
	Token   string
	Mark    string // the move's own mark on what it brings. It is a label in virtax, where names need not be unique
	Agent   string // host:port where this host reaches its agent
	Tunnel  string // host:port where the tunnels lead. Both ends use the same port
	Host    string // this host's address, as the machine sees it
	Range   string // of those public ports, if it needs some
}

func (x machine) client() wire.Client {
	return wire.Client{Address: x.Agent, Token: x.Token}
}

// near says that this host reaches the machine at its own address.
func (x machine) near() bool { return strings.HasPrefix(x.Tunnel, x.Address+":") }

// reachable learns how this host reaches the machine. A virtax worker has a route to it. Any other host goes through two public
// ports, for the agent and the tunnels, which let in nobody but this host. So a Docker host needs nothing of virtax but vx.
func (m *move) reachable(ctx context.Context) error {
	x := &m.j.Machine
	x.Agent, x.Tunnel = fmt.Sprintf("%s:%d", x.Address, wire.Port), fmt.Sprintf("%s:%d", x.Address, wire.Tunnel)
	self, device, err := pathTo(ctx, x.Address)
	x.Host = self
	if err != nil || strings.HasPrefix(device, "virtax") {
		return err
	}
	all, err := ranges(ctx)
	if err != nil {
		return err
	}
	for _, r := range all {
		if m.Range != "" && m.Range != r.Name {
			continue
		}
		x.Range = r.Name
		if x.Host = m.As; x.Host == "" {
			outside, _, _ := strings.Cut(r.Blocks[0], "/")
			if x.Host, _, err = pathTo(ctx, outside); err != nil {
				return err
			}
		}
		var agent, tunnel struct {
			ID, Address string
			Port        int
		}
		open := []string{"port", "allocate", r.Name, "--name", x.Name, "--label", x.label(), "--from", x.Host + "/32"}
		if err := vx(ctx, &agent, append(open, "tcp", "--to", fmt.Sprintf("%s:eth0:%d", x.ID, wire.Port))...); err != nil {
			return err
		}
		if err := vx(ctx, &tunnel, append(open, "udp")...); err != nil {
			return err
		}
		x.Agent, x.Tunnel = fmt.Sprintf("%s:%d", agent.Address, agent.Port), fmt.Sprintf("%s:%d", tunnel.Address, tunnel.Port)
		return vx(ctx, nil, "port", "route", tunnel.ID, "--to", fmt.Sprintf("%s:eth0:%d", x.ID, tunnel.Port))
	}
	return errors.New("this host is no virtax worker, so it can reach the machine only through public ports, and virtax has no range for them (vx range list)")
}

type addressRange struct {
	Name, Use string
	Blocks    []string
}

// ranges are those that public ports can be taken from.
func ranges(ctx context.Context) ([]addressRange, error) {
	var all struct{ Ranges []addressRange }
	err := vx(ctx, &all, "range", "list")
	return slices.DeleteFunc(all.Ranges, func(r addressRange) bool { return r.Use != "ports" || len(r.Blocks) == 0 }), err
}

func vx(ctx context.Context, into any, args ...string) (err error) {
	if into == nil {
		_, err = run.Out(ctx, "vx", args...)
	} else {
		err = run.JSON(ctx, into, "vx", append([]string{args[0], args[1], "--json"}, args[2:]...)...)
	}
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("virtax did not answer in time: %w", err)
	}
	return err
}

type named struct {
	ID    string
	Name  string
	Ready bool
	Size  json.RawMessage // of a disk, in bytes
}

func newToken() string {
	raw := make([]byte, 24)
	rand.Read(raw)
	return hex.EncodeToString(raw)
}

// network finds the network for the machines, or makes it. While a container is on its way back to a point, its address belongs to no
// machine, and it needs that very one again. So the network has a block of addresses that virtax gives to nobody else. This one is far
// from the first ones of the block that virtax has unless somebody chose another. Then it refuses, and it has to go without.
func (m *move) network(ctx context.Context) (id, block string, err error) {
	var all struct{ Networks []thing }
	if err := vx(ctx, &all, "network", "list"); err != nil {
		return "", "", err
	}
	for _, n := range all.Networks {
		if n.Name == m.Network || n.ID == m.Network {
			return n.ID, n.Range, nil
		}
	}
	const far = "10.127.224.0/20"
	var n named
	if vx(ctx, &n, "network", "create", "--name", m.Network, "--range", far) == nil {
		return n.ID, far, nil
	}
	err = vx(ctx, &n, "network", "create", "--name", m.Network)
	return n.ID, "", err
}

// farIn chooses an address in the second half of a block. All that say nothing, such as forks, get the first one that is free.
func farIn(block string) string {
	p, err := netip.ParsePrefix(block)
	if err != nil || !p.Addr().Is4() || p.Bits() > 28 {
		return ""
	}
	half := uint32(1) << (31 - p.Bits())
	first := p.Masked().Addr().As4()
	return netip.AddrFrom4([4]byte(binary.BigEndian.AppendUint32(nil, binary.BigEndian.Uint32(first[:])+half+mrand.Uint32N(half-1)))).String()
}

// landingDisk finds the prepared disk for these versions of the two programs, or makes it. It is made once, and of two moves
// that need it at the same time, one waits for the other.
func (m *move) landingDisk(ctx context.Context, network string) (_ string, err error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	io.WriteString(sum, baseImage+packages)
	for _, path := range []string{self, m.CRIU} {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		_, err = io.Copy(sum, f)
		f.Close()
		if err != nil {
			return "", err
		}
	}
	name := "transplant-" + hex.EncodeToString(sum.Sum(nil))[:12]
	held, err := claim(filepath.Join(journals, "disk"), 10*time.Minute)
	if err != nil {
		return "", err
	}
	defer held.Close()
	var all struct{ Disks []named }
	if err := vx(ctx, &all, "disk", "list"); err != nil {
		return "", err
	}
	for _, d := range all.Disks {
		if d.Name == name && d.Ready {
			return d.ID, nil
		}
	}
	if l, ok := roomFor(ctx, ""); ok {
		if err := l.takes(gib, "the disk that machines start from"); err != nil {
			return "", err
		}
	}
	m.Say("making the disk that machines start from, once")
	label := "transplant-disk=" + newToken()[:16]
	note := filepath.Join(journals, "disk", "unfinished")
	if left, err := os.ReadFile(note); err == nil { // by one that was killed
		if err := remove(ctx, string(left)); err != nil {
			return "", err
		}
	}
	if err := os.WriteFile(note, []byte(label), 0o600); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, abandon(ctx, label))
		}
		os.Remove(note)
	}()
	// virtax itself waits for ever, for example while its storage pool has no room.
	limited, cancel := context.WithTimeoutCause(ctx, 10*time.Minute, errors.New("virtax did not finish the disk that machines start from within ten minutes. Is its storage pool full? vx node list --json shows poolFree"))
	defer cancel()
	defer func() {
		if err != nil && limited.Err() != nil {
			err = context.Cause(limited)
		}
	}()
	var disk, builder named
	if err := vx(limited, &disk, "disk", "from-image", baseImage, "--name", name+"-unfinished", "--label", label); err != nil {
		return "", err
	}
	if err := vx(limited, nil, "disk", "wait", disk.ID); err != nil {
		return "", err
	}
	if err := vx(limited, &builder, "machine", "create", disk.ID, "--name", name+"-builder", "--label", label, "--cpus", "2", "--memory", "1G", "--net", "eth0="+network, "--wait", "--", "sleep", "infinity"); err != nil {
		return "", err
	}
	// Its writes need not reach the disk one by one, because until the machine has stopped nobody uses it. Others wait less then.
	install := "export DEBIAN_FRONTEND=noninteractive; echo force-unsafe-io > /etc/dpkg/dpkg.cfg.d/fast; apt-get update -qq && apt-get install -y -qq --no-install-recommends " + packages +
		" && apt-get clean && rm -rf /var/lib/apt/lists/* /etc/dpkg/dpkg.cfg.d/fast && mkdir -p /var/lib/transplant && chmod 700 /var/lib/transplant && sync"
	if err := vx(limited, nil, "machine", "exec", builder.ID, "--no-terminal", "--", "sh", "-c", install); err != nil {
		return "", err
	}
	for from, to := range map[string]string{self: "/usr/local/bin/transplant", m.CRIU: "/usr/local/sbin/criu"} {
		if err := vx(limited, nil, "machine", "fs", "write", builder.ID, to, "--input", from, "--mode", "755"); err != nil {
			return "", err
		}
	}
	if err := vx(limited, nil, "machine", "stop", builder.ID, "--wait"); err != nil {
		return "", err
	}
	if err := vx(limited, nil, "machine", "remove", builder.ID); err != nil {
		return "", err
	}
	// The name says that it is complete, so it comes last.
	if err := vx(limited, nil, "disk", "update", disk.ID, "--name", name); err != nil {
		return "", err
	}
	// The one that this host had made for an earlier version is of no use any more.
	made := filepath.Join(journals, "disk", "made")
	if old, err := os.ReadFile(made); err == nil {
		vx(ctx, nil, "disk", "remove", string(old))
	}
	return disk.ID, os.WriteFile(made, []byte(disk.ID), 0o600)
}

var errSlow = errors.New("virtax did not copy a disk within two minutes. Is its storage pool full? vx node list --json shows poolFree")

// takes says how much room the container's files need, and how much of that in virtax's storage. What is in memory here is so there too.
// What the program writes meanwhile comes on top, and nobody knows how much that is: see watch.
func (m *move) takes() (all, stored int64) {
	for i, source := range m.c.Sources {
		n := diskUsed(source)
		all += n
		if m.c.Trees[i].Memory == 0 {
			stored += n
		}
	}
	return all, stored
}

func (m *move) makeMachine(ctx context.Context) error {
	used, stored := m.takes()
	room := func(machine string) error {
		if l, ok := roomFor(ctx, machine); ok {
			return l.takes(uint64(stored)+spare, "the files of this container")
		}
		return nil
	}
	if err := room(""); err != nil {
		return err
	}
	network, block, err := m.network(ctx)
	if err != nil {
		return err
	}
	landing, err := m.landingDisk(ctx, network)
	if err != nil {
		return err
	}
	x := &m.j.Machine
	if x.Name = m.Machine; x.Name == "" {
		x.Name = m.c.Name + "-" + newToken()[:6]
	}
	x.Token, x.Mark = newToken(), newToken()[:16]
	// The journal first: if this process dies while the machine is made, recovery finds the machine by its mark.
	if err := m.j.write(); err != nil {
		return err
	}
	memory := m.Memory
	if memory == 0 {
		// The checkpoint need not fit in beside the processes made from it. But a machine with room for its files too is a faster one.
		memory = max(1<<30, m.c.Memory+m.c.Memory/4+768<<20+m.c.Making)
	}
	const mib = 1 << 20
	labels := []string{x.label(), of(m.c.ID)}
	if m.Fork {
		labels = append(labels, "transplant-fork="+x.Mark)
	}
	labelled := []string{"--name", x.Name}
	for _, l := range labels {
		labelled = append(labelled, "--label", l)
	}
	var disk named
	if err := vx(ctx, &disk, append([]string{"disk", "copy", landing}, labelled...)...); err != nil {
		return err
	}
	if err := sign(ctx, "disk", disk.ID, labels...); err != nil {
		return err
	}
	limited, cancel := context.WithTimeoutCause(ctx, 2*time.Minute, errSlow)
	defer cancel()
	if err := vx(limited, nil, "disk", "wait", disk.ID); err != nil {
		return cmp.Or(context.Cause(limited), err)
	}
	has, _ := strconv.ParseInt(strings.Trim(string(disk.Size), `"`), 10, 64)
	if needs := 6 + (used*3/2)>>30; has < needs<<30 {
		if err := vx(ctx, nil, "disk", "grow", disk.ID, fmt.Sprintf("%dG", needs)); err != nil {
			return err
		}
	}
	egress := "eth0=all"
	if m.NoInternet {
		egress = "eth0=none" // what the move needs are answers to this host, which it is never kept from
	}
	made := func(at string) (string, error) {
		return create(ctx, append(append([]string{disk.ID}, labelled...), "--cpus", fmt.Sprint(m.CPUs), "--memory", fmt.Sprintf("%dM", (memory+mib-1)/mib),
			"--net", "eth0="+network+at, "--egress", egress, "--command", "/usr/local/bin/transplant", "--", "land")...)
	}
	at := farIn(block)
	id, err := "", error(nil)
	if at != "" && !m.Fork {
		id, err = made(":" + at)
	}
	if id == "" && (err == nil || whoHas(ctx, at) != "") { // no address was chosen, or somebody has it
		id, err = made("")
	}
	if err != nil {
		return err
	}
	x.ID = id
	if err := sign(ctx, "machine", id, labels...); err != nil {
		return err
	}
	if err := x.started(ctx); err != nil {
		return err
	}
	// Only now it is known which worker it is on. virtax chooses that by processors and memory, and not by the room for files.
	if err := room(x.ID); err != nil {
		return err
	}
	ctx, done := context.WithTimeout(ctx, 30*time.Second)
	defer done()
	if err := m.reachable(ctx); err != nil {
		return err
	}
	if err := m.j.write(); err != nil {
		return err
	}
	token := filepath.Join(m.c.dir(), "token")
	if err := os.WriteFile(token, []byte(x.Token), 0o600); err != nil {
		return err
	}
	defer os.Remove(token)
	return vx(ctx, nil, "machine", "fs", "write", x.ID, "/var/lib/transplant/token", "--input", token, "--mode", "600")
}

// addressIn finds the first IPv4 address under a key "address", wherever it is.
func addressIn(raw json.RawMessage) string {
	var v any
	json.Unmarshal(raw, &v)
	var look func(any) string
	look = func(v any) string {
		switch v := v.(type) {
		case map[string]any:
			if a, ok := v["address"].(string); ok && net.ParseIP(a).To4() != nil {
				return a
			}
			for _, inner := range v {
				if a := look(inner); a != "" {
					return a
				}
			}
		case []any:
			for _, inner := range v {
				if a := look(inner); a != "" {
					return a
				}
			}
		}
		return ""
	}
	return look(v)
}

func diskUsed(path string) (total int64) {
	seen := map[mirror.Inode]bool{}
	filepath.WalkDir(path, func(path string, d os.DirEntry, err error) error {
		var st unix.Stat_t
		if err != nil || unix.Lstat(path, &st) != nil {
			return nil
		}
		if st.Nlink > 1 && !d.IsDir() { // one file with many names, such as all the commands of busybox
			i := mirror.Inode{Dev: st.Dev, Ino: st.Ino}
			if seen[i] {
				return nil
			}
			seen[i] = true
		}
		total += st.Blocks * 512
		return nil
	})
	return total
}

// started waits until the machine runs, and learns its address. vx can wait too, but for ever: a machine that was stopped
// before it ever ran looks like one that has not started yet.
func (x *machine) started(ctx context.Context) error {
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var raw json.RawMessage
		if err := vx(ctx, &raw, "machine", "get", x.ID); err != nil {
			return err
		}
		var now struct{ Phase string }
		if err := json.Unmarshal(raw, &now); err != nil {
			return err
		}
		if x.Address = addressIn(raw); now.Phase == "running" && x.Address != "" {
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("machine %s did not start within 20 s: it is %s", x.ID, now.Phase)
		}
	}
}

func (x machine) label() string { return "transplant=" + x.Mark }

// giveUp removes all that a move made in virtax.
func (x machine) giveUp(ctx context.Context) error {
	if x.Mark == "" {
		return nil
	}
	return abandon(ctx, x.label())
}
