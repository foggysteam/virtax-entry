package mover

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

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
	Made    bool   // by this move, so it goes with it
	Mark    string // the move's own mark on what it brings. It is a label in virtax, where names need not be unique
	Agent   string // host:port where this host reaches its agent
	Tunnel  string // host:port where the tunnels lead. Both ends use the same port
	Host    string // this host's address, as the machine sees it
	Local   bool   // the machine is on this host, so what goes there need not be encrypted
}

func (x machine) client() wire.Client {
	return wire.Client{Address: x.Agent, Token: x.Token, Sealed: !x.Local}
}

// near says that this host reaches the machine at its own address.
func (x machine) near() bool { return strings.HasPrefix(x.Tunnel, x.Address+":") }

// find learns how this host reaches the machine. A virtax worker has a route to it. Any other host goes through two public
// ports, for the agent and the tunnels, which let in nobody but this host. So a Docker host needs nothing of virtax but vx.
func (m *move) find(ctx context.Context) error {
	x := &m.j.Machine
	x.Agent, x.Tunnel = fmt.Sprintf("%s:%d", x.Address, wire.Port), fmt.Sprintf("%s:%d", x.Address, wire.Tunnel)
	self, device, err := pathTo(ctx, x.Address)
	x.Host, x.Local = self, err == nil && strings.HasPrefix(device, "virtax")
	if !x.Made || x.Local {
		return err
	}
	var all struct {
		Ranges []struct {
			Name, Use string
			Blocks    []string
		}
	}
	if err := vx(ctx, &all, "range", "list"); err != nil {
		return err
	}
	for _, r := range all.Ranges {
		if r.Use != "ports" || len(r.Blocks) == 0 || m.Range != "" && m.Range != r.Name {
			continue
		}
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

// closePorts gives back what find took.
func (x machine) closePorts(ctx context.Context) error {
	var all struct{ Ports []named }
	if err := vx(ctx, &all, "port", "list", "--label", x.label()); err != nil {
		return err
	}
	var errs []error
	for _, p := range all.Ports {
		errs = append(errs, vx(ctx, nil, "port", "release", p.ID))
	}
	return errors.Join(errs...)
}

func vx(ctx context.Context, into any, args ...string) error {
	if into == nil {
		_, err := run.Out(ctx, "vx", args...)
		return err
	}
	return run.JSON(ctx, into, "vx", append([]string{args[0], args[1], "--json"}, args[2:]...)...)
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

func (m *move) network(ctx context.Context) (string, error) {
	var all struct{ Networks []named }
	if err := vx(ctx, &all, "network", "list"); err != nil {
		return "", err
	}
	for _, n := range all.Networks {
		if n.Name == m.Network || n.ID == m.Network {
			return n.ID, nil
		}
	}
	var n named
	return n.ID, vx(ctx, &n, "network", "create", "--name", m.Network)
}

// landingDisk finds the prepared disk for these versions of the two programs, or makes it. It is made once.
func (m *move) landingDisk(ctx context.Context, network string) (string, error) {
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
	var all struct{ Disks []named }
	if err := vx(ctx, &all, "disk", "list"); err != nil {
		return "", err
	}
	for _, d := range all.Disks {
		if d.Name == name && d.Ready {
			return d.ID, nil
		}
	}
	m.Say("making the disk that machines start from, once")
	var disk, builder named
	if err := vx(ctx, &disk, "disk", "from-image", baseImage, "--name", name+"-unfinished"); err != nil {
		return "", err
	}
	if err := vx(ctx, nil, "disk", "wait", disk.ID); err != nil {
		return "", err
	}
	if err := vx(ctx, &builder, "machine", "create", disk.ID, "--name", name+"-builder", "--cpus", "2", "--memory", "1G", "--net", "eth0="+network, "--wait", "--", "sleep", "infinity"); err != nil {
		return "", err
	}
	// Its writes need not reach the disk one by one, because until the machine has stopped nobody uses it. Others wait less then.
	install := "export DEBIAN_FRONTEND=noninteractive; echo force-unsafe-io > /etc/dpkg/dpkg.cfg.d/fast; apt-get update -qq && apt-get install -y -qq --no-install-recommends " + packages +
		" && apt-get clean && rm -rf /var/lib/apt/lists/* /etc/dpkg/dpkg.cfg.d/fast && mkdir -p /var/lib/transplant && chmod 700 /var/lib/transplant && sync"
	if err := vx(ctx, nil, "machine", "exec", builder.ID, "--no-terminal", "--", "sh", "-c", install); err != nil {
		return "", err
	}
	for from, to := range map[string]string{self: "/usr/local/bin/transplant", m.CRIU: "/usr/local/sbin/criu"} {
		if err := vx(ctx, nil, "machine", "fs", "write", builder.ID, to, "--input", from, "--mode", "755"); err != nil {
			return "", err
		}
	}
	if err := vx(ctx, nil, "machine", "stop", builder.ID, "--wait"); err != nil {
		return "", err
	}
	if err := vx(ctx, nil, "machine", "remove", builder.ID); err != nil {
		return "", err
	}
	// The name says that it is complete, so it comes last.
	return disk.ID, vx(ctx, nil, "disk", "update", disk.ID, "--name", name)
}

func (m *move) makeMachine(ctx context.Context) error {
	network, err := m.network(ctx)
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
	x.Token, x.Made, x.Mark = newToken(), true, newToken()[:16]
	// The journal first: if this process dies while the machine is made, recovery finds the machine by its mark.
	if err := m.j.write(); err != nil {
		return err
	}
	var used int64
	for _, source := range m.c.Sources {
		used += diskUsed(source)
	}
	memory := m.Memory
	if memory == 0 {
		// Twice: the checkpoint and the processes made from it are there at the same time.
		memory = max(1<<30, m.c.Memory*2+768<<20)
	}
	const mib = 1 << 20
	var disk, made named
	if err := vx(ctx, &disk, "disk", "copy", landing, "--name", x.Name, "--label", x.label()); err != nil {
		return err
	}
	if err := vx(ctx, nil, "disk", "wait", disk.ID); err != nil {
		return err
	}
	has, _ := strconv.ParseInt(strings.Trim(string(disk.Size), `"`), 10, 64)
	if needs := 6 + (used*3/2)>>30; has < needs<<30 {
		if err := vx(ctx, nil, "disk", "grow", disk.ID, fmt.Sprintf("%dG", needs)); err != nil {
			return err
		}
	}
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		err := vx(ctx, &made, "machine", "create", disk.ID, "--name", x.Name, "--label", x.label(), "--cpus", fmt.Sprint(m.CPUs), "--memory", fmt.Sprintf("%dM", (memory+mib-1)/mib),
			"--net", "eth0="+network, "--command", "/usr/local/bin/transplant", "--", "land")
		if err == nil {
			break
		}
		// No room. The memory of a machine that was just removed, such as a rehearsal's, comes back a little later.
		var ended *exec.ExitError
		if !errors.As(err, &ended) || ended.ExitCode() != 5 || time.Now().After(end) {
			return err
		}
	}
	x.ID = made.ID
	if err := x.started(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := m.find(ctx); err != nil {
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
	filepath.WalkDir(path, func(path string, _ os.DirEntry, err error) error {
		var st unix.Stat_t
		if err == nil && unix.Lstat(path, &st) == nil {
			total += st.Blocks * 512
		}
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

// giveUp removes the copy, and the machine too if the move made it.
func (x machine) giveUp(ctx context.Context) error {
	if x.Name == "" || x.Made && x.Mark == "" {
		return nil
	}
	if !x.Made {
		return x.client().Call(ctx, "drop", wire.Which{Move: x.Mark}, nil)
	}
	var machines struct{ Machines []named }
	if err := vx(ctx, &machines, "machine", "list", "--label", x.label()); err != nil {
		return err
	}
	errs := []error{x.closePorts(ctx)}
	for _, found := range machines.Machines {
		vx(ctx, nil, "machine", "stop", found.ID, "--force", "--wait")
		errs = append(errs, vx(ctx, nil, "machine", "remove", found.ID))
	}
	var disks struct{ Disks []named }
	if err := vx(ctx, &disks, "disk", "list", "--label", x.label()); err != nil {
		return err
	}
	for _, d := range disks.Disks {
		errs = append(errs, vx(ctx, nil, "disk", "remove", d.ID))
	}
	return errors.Join(errs...)
}
