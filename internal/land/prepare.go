package land

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/run"
	"transplant/internal/wire"
)

const netns = "ctr"

// prepare does everything that can be done before the container stops: directories, cgroup, network, runtime bundle.
func (a *agent) prepare(ctx context.Context, p wire.Prepare) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state != nil {
		return errors.New("this machine already holds a container")
	}
	if err := clean(); err != nil {
		return err
	}
	for _, dir := range []string{"rootfs", "binds", "images", "shmem", "bundle"} {
		if err := os.MkdirAll(at(dir), 0o755); err != nil {
			return err
		}
	}
	// The checkpoint is needed once, and has no business on the disk. What does not fit makes the move fail before the freeze.
	if err := unix.Mount("images", at("images"), "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "size=100%,mode=700"); err != nil {
		return err
	}
	// Like the kernel's own place for shared memory, this one has no limit but the container's.
	if err := unix.Mount("shmem", at("shmem"), "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "size=0,nr_inodes=0,mode=700"); err != nil {
		return err
	}
	if err := mounts(p); err != nil {
		return err
	}
	steadily(true)
	s := &state{Prepare: p}
	spec, masked, sysctls, err := bundle(p)
	if err != nil {
		return err
	}
	host, err := hello(wire.Hello{Masked: masked})
	if err != nil {
		return err
	}
	s.AppArmor, s.Missing = host.AppArmor, host.Missing
	if err := os.WriteFile(at("bundle", "config.json"), spec, 0o600); err != nil {
		return err
	}
	if err := makeCgroup(p.Cgroup); err != nil {
		return err
	}
	if err := network(ctx, p, sysctls); err != nil {
		return err
	}
	a.state = s
	if err := errors.Join(a.answerNames(), makePlace()); err != nil {
		return err
	}
	return a.save()
}

// steadily makes this kernel write the files to the disk as they come. It would collect them and write them all at once, and
// the container, which may be on the same disk, would have to wait for that.
func steadily(yes bool) {
	const dirty = "/proc/sys/vm/dirty_"
	if yes {
		os.WriteFile(dirty+"background_bytes", []byte(strconv.Itoa(8<<20)), 0)
		os.WriteFile(dirty+"bytes", []byte(strconv.Itoa(32<<20)), 0)
	} else { // the kernel's own values
		os.WriteFile(dirty+"background_ratio", []byte("10"), 0)
		os.WriteFile(dirty+"ratio", []byte("20"), 0)
	}
}

// mounts makes the places that the container's volumes come from.
func mounts(p wire.Prepare) error {
	// The runtime mounts volumes as slaves, and a slave needs a shared mount to belong to.
	if err := unix.Mount(at("binds"), at("binds"), "", unix.MS_BIND, ""); err != nil {
		return err
	}
	if err := unix.Mount("", at("binds"), "", unix.MS_SHARED, ""); err != nil {
		return err
	}
	for i, t := range p.Trees {
		if t.Memory > 0 {
			if err := os.MkdirAll(tree(i), 0o755); err != nil {
				return err
			}
			if err := unix.Mount("shm", tree(i), "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, fmt.Sprintf("size=%d", t.Memory)); err != nil {
				return err
			}
		}
	}
	return nil
}

// bundle fits the runtime's own description of the container to this machine.
func bundle(p wire.Prepare) (spec []byte, masked []string, sysctls map[string]string, err error) {
	var c map[string]any
	d := json.NewDecoder(bytes.NewReader(p.Spec))
	d.UseNumber() // limits such as 9223372036854771712 do not survive a float
	if err := d.Decode(&c); err != nil {
		return nil, nil, nil, err
	}
	object := func(v any) map[string]any { m, _ := v.(map[string]any); return m }
	list := func(v any) []any { l, _ := v.([]any); return l }
	root, linux, process := object(c["root"]), object(c["linux"]), object(c["process"])
	if root == nil || linux == nil || process == nil {
		return nil, nil, nil, errors.New("the runtime's config.json has no root, linux or process")
	}
	delete(c, "hooks")
	root["path"] = tree(0)
	if lsm, _ := os.ReadFile("/sys/kernel/security/lsm"); !strings.Contains(string(lsm), "apparmor") {
		delete(process, "apparmorProfile")
	}
	for _, ns := range list(linux["namespaces"]) {
		if n := object(ns); n["type"] == "network" {
			n["path"] = "/run/netns/" + netns
		}
	}
	next := 1
	for _, m := range list(c["mounts"]) {
		if mount := object(m); mount["type"] == "bind" {
			if next >= len(p.Trees) || p.Trees[next].At != mount["destination"] {
				return nil, nil, nil, fmt.Errorf("no files were announced for %v", mount["destination"])
			}
			mount["source"] = tree(next)
			next++
		}
	}
	linux["cgroupsPath"] = p.Cgroup
	if r := object(linux["resources"]); r != nil {
		number, err := disk(base)
		if err != nil {
			return nil, nil, nil, err
		}
		limits(r, number, runtime.NumCPU())
	}
	for _, path := range list(linux["maskedPaths"]) {
		if text, ok := path.(string); ok {
			masked = append(masked, text)
		}
	}
	sysctls = map[string]string{}
	for name, value := range object(linux["sysctl"]) {
		if text, ok := value.(string); ok && strings.HasPrefix(name, "net.") {
			sysctls[name] = text
		}
	}
	spec, err = json.Marshal(c)
	return spec, masked, sysctls, err
}

// disk is the number of the whole disk that something is on.
func disk(of string) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Stat(of, &st); err != nil {
		return 0, err
	}
	dir := fmt.Sprintf("/sys/dev/block/%d:%d", unix.Major(st.Dev), unix.Minor(st.Dev))
	if _, err := os.Stat(dir + "/partition"); err != nil {
		return st.Dev, nil
	}
	text, err := os.ReadFile(dir + "/../dev")
	if err != nil {
		return 0, err
	}
	var major, minor uint32
	if _, err := fmt.Sscanf(string(text), "%d:%d", &major, &minor); err != nil {
		return 0, fmt.Errorf("%s: %w", dir, err)
	}
	return unix.Mkdev(major, minor), nil
}

// limits fits what the container may use to this machine. How fast it may read and write is said with the numbers of the old host's
// disks. Here everything it has is on one disk, so of several such limits the strictest holds. And if it was given processors
// that this machine does not have, it gets as many others.
func limits(resources map[string]any, disk uint64, processors int) {
	io, _ := resources["blockIO"].(map[string]any)
	for _, name := range []string{"throttleReadBpsDevice", "throttleWriteBpsDevice", "throttleReadIOPSDevice", "throttleWriteIOPSDevice"} {
		strictest := uint64(0)
		all, _ := io[name].([]any)
		for _, x := range all {
			one, _ := x.(map[string]any)
			if rate, err := strconv.ParseUint(fmt.Sprint(one["rate"]), 10, 64); err == nil && rate > 0 && (strictest == 0 || rate < strictest) {
				strictest = rate
			}
		}
		if delete(io, name); strictest > 0 {
			io[name] = []any{map[string]any{"major": unix.Major(disk), "minor": unix.Minor(disk), "rate": strictest}}
		}
	}
	cpu, _ := resources["cpu"].(map[string]any)
	delete(cpu, "mems") // there is one kind of memory here
	if set, _ := cpu["cpus"].(string); set != "" {
		n, last := 0, 0
		for _, part := range strings.Split(set, ",") {
			from, to, several := strings.Cut(strings.TrimSpace(part), "-")
			if !several {
				to = from
			}
			a, err1 := strconv.Atoi(from)
			b, err2 := strconv.Atoi(to)
			if err1 != nil || err2 != nil || b < a {
				return // the runtime knows better what that means, or says that it does not
			}
			n, last = n+b-a+1, max(last, b)
		}
		if n >= processors {
			delete(cpu, "cpus")
		} else if last >= processors {
			cpu["cpus"] = fmt.Sprintf("0-%d", n-1)
		}
	}
}

// makeCgroup gives the container the cgroup path it had, with every controller this kernel has.
func makeCgroup(path string) error {
	const mount = "/sys/fs/cgroup"
	if _, err := os.Stat(mount + "/cgroup.controllers"); err != nil {
		if err := os.MkdirAll(mount, 0o755); err != nil {
			return err
		}
		if err := unix.Mount("cgroup2", mount, "cgroup2", 0, ""); err != nil {
			return fmt.Errorf("mount cgroup2: %w", err)
		}
	}
	dir := mount
	for _, part := range append([]string{""}, strings.Split(strings.Trim(filepath.Dir(path), "/."), "/")...) {
		dir = filepath.Join(dir, part)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		controllers, err := os.ReadFile(dir + "/cgroup.controllers")
		if err != nil {
			return err
		}
		for _, c := range strings.Fields(string(controllers)) {
			// One at a time: a controller that cannot be passed on must not keep the others back.
			os.WriteFile(dir+"/cgroup.subtree_control", []byte("+"+c), 0)
		}
	}
	return os.MkdirAll(filepath.Join(mount, path), 0o755) // its shared memory comes before its processes
}

// network gives the container's network namespace the interfaces it had, each at the end of a tunnel to the bridge it was on.
// But the tunnels do not know yet where the other end is, so nothing comes out of them: see speak. The copy's first packets
// wait in the kernel's queue for the gateway's hardware address.
func network(ctx context.Context, p wire.Prepare, sysctls map[string]string) error {
	run.Out(ctx, "ip", "netns", "del", netns)
	if _, err := run.Out(ctx, "ip", "netns", "add", netns); err != nil {
		return err
	}
	var routes []struct{ Dev string }
	if err := run.JSON(ctx, &routes, "ip", "-j", "route", "get", p.OldHost); err != nil || len(routes) == 0 {
		return fmt.Errorf("no route to the old host %s: %v", p.OldHost, err)
	}
	if err := wall(ctx, p); err != nil {
		return err
	}
	var lines strings.Builder
	for i, n := range p.Nets {
		fmt.Fprintf(&lines, "link add tp%d mtu %d type vxlan id %d dstport %d srcport %d %d dev %s nolearning noudpcsum\n", i, n.MTU, n.VNI, p.Tunnel, p.Tunnel, p.Tunnel+1, routes[0].Dev)
		fmt.Fprintf(&lines, "link set tp%d netns %s name %s\n", i, netns, n.Name)
	}
	if _, err := run.In(ctx, lines.String(), "ip", "-batch", "-"); err != nil {
		return err
	}
	for name, value := range sysctls {
		if _, err := run.In(ctx, value, "ip", "netns", "exec", netns, "tee", "/proc/sys/"+strings.ReplaceAll(name, ".", "/")); err != nil {
			return err
		}
	}
	// Other containers on its networks are asked for their addresses while the gate is still closed. The kernel would ask again
	// only a second later, so it asks more often until the copy has been released.
	if err := asks(ctx, p, "3600", "20"); err != nil {
		return err
	}
	if _, err := run.In(ctx, "link set lo up\n"+addresses(p), "ip", "-n", netns, "-batch", "-"); err != nil {
		return err
	}
	return nil
}

// asks says how often, and at what interval in ms, the container's network asks for a hardware address.
func asks(ctx context.Context, p wire.Prepare, times, interval string) error {
	for _, n := range p.Nets {
		for name, value := range map[string]string{"mcast_solicit": times, "retrans_time_ms": interval} {
			if _, err := run.In(ctx, value, "ip", "netns", "exec", netns, "tee", "/proc/sys/net/ipv4/neigh/"+n.Name+"/"+name); err != nil {
				return err
			}
		}
	}
	return nil
}

func addresses(p wire.Prepare) string {
	var lines strings.Builder
	for _, n := range p.Nets {
		fmt.Fprintf(&lines, "link set %s address %s up\n", n.Name, n.MAC)
		fmt.Fprintf(&lines, "addr add %s dev %s\n", n.Address, n.Name)
	}
	for _, n := range p.Nets {
		for _, r := range n.Routes {
			if r.Via != "" {
				fmt.Fprintf(&lines, "route replace %s via %s dev %s\n", r.To, r.Via, n.Name)
			} else {
				fmt.Fprintf(&lines, "route replace %s dev %s\n", r.To, n.Name)
			}
		}
	}
	return lines.String()
}

// release lets the copy speak. The mover calls it only after it opened the gate on the old host. So two locks keep the copy
// silent, one on each side, and if the old host loses its own, with its power or with its firewall, this one still holds. That
// it was opened is on the disk before it is: a copy that says it was never released was never heard by anybody.
func (a *agent) release(ctx context.Context, args wire.Which) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil && a.left != nil && a.left.Move == args.Move {
		// Nobody has heard the copy, or it would say that it was released. The original still has all that is lost here.
		return errors.New("this machine has started again since the copy was made, so the copy's memory is gone. It was never released")
	}
	if a.state == nil || a.state.Move != args.Move {
		return errors.New("nothing to release")
	}
	if a.down { // it was released before, and the container does not run
		if err := a.begin(ctx); err != nil {
			return err
		}
		a.openPorts()
		return nil
	}
	first := !a.state.Released // the mover asks again when it is not sure
	if first {
		a.state.Released = true
		if err := noteReleased(a.state.Move); err == nil {
			a.unsaved = true // the rest has time
		} else if err := a.save(); err != nil {
			a.state.Released = false
			return err
		}
	}
	if err := a.speak(ctx); err != nil {
		return err
	}
	if first {
		a.settled(a.state.Prepare)
	}
	a.openPorts()
	return nil
}

// settled ends what was only good for the move.
func (a *agent) settled(p wire.Prepare) {
	go func() {
		time.Sleep(time.Second)
		asks(context.Background(), p, "3", "1000") // as it is everywhere
		steadily(false)
	}()
	go func() {
		// What the restore did not need after all is taken again, before the host fetches it all at once.
		a.warmth.gather(128<<20, 32<<20, 0)
		a.warmth.giveBack()
	}()
}

// wall lets the tunnels speak only from this machine's address, and hear nobody but the old host. The kernel does not look at who
// sent what comes out of a tunnel, and any other machine of the same network can send something here.
func wall(ctx context.Context, p wire.Prepare) error {
	_, err := run.In(ctx, fmt.Sprintf("table inet wall\ndelete table inet wall\ntable inet wall {\n  chain out { type filter hook output priority 0; udp dport %[1]d ip saddr != %[2]s counter drop; }\n"+
		"  chain in { type filter hook input priority 0; udp dport %[1]d ip saddr != %[3]s drop; }\n}\n", p.Tunnel, p.Machine, p.OldHost), "nft", "-f", "-")
	return err
}

// speak tells the tunnels where their other end is, and the container's network the gateway's hardware address, for which its
// first packets wait. The tunnels only speak from this machine's address. A fork wakes up with the same tunnels and in the
// middle of the same connections, but with another address, so not one packet of it gets out before the agent has noticed.
func (a *agent) speak(ctx context.Context) error {
	if err := wall(ctx, a.state.Prepare); err != nil {
		return err
	}
	var lines strings.Builder
	for _, n := range a.state.Nets {
		fmt.Fprintf(&lines, "link set %s type vxlan id %d remote %s\n", n.Name, n.VNI, a.state.OldHost)
		if n.Gateway != "" {
			fmt.Fprintf(&lines, "neigh replace %s lladdr %s dev %s nud reachable\n", n.Gateway, n.GatewayMAC, n.Name)
		}
	}
	_, err := run.In(ctx, lines.String(), "ip", "-n", netns, "-batch", "-")
	return err
}
