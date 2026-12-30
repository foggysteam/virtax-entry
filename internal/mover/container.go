package mover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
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

// link is one interface of the container, seen from both ends.
type link struct {
	wire.Net
	Veth      string // the end on this host
	Bridge    string
	BridgeMTU int
	Tunnel    string // the tunnel that takes the veth's place on the bridge
	Network   string // what Docker calls the network, and the container on it
	Names     []string
}

func (l link) ip() string { ip, _, _ := strings.Cut(l.Address, "/"); return ip }

type container struct {
	ID, Name string
	PID      int
	Spec     json.RawMessage
	Cgroup   string
	Trees    []wire.Tree
	Sources  []string // where Trees are on this host
	Links    []link
	Ports    []int                // published to the outside
	Private  []int                // exposed only, or published to this host alone
	Opened   map[string][]binding // this host's ports that lead to it
	Service  string               // what docker compose knows it by
	Masked   []string
	Stdio    []string
	Restart  restartPolicy
	Stop     int                 // the signal that ends it
	Names    map[string][]string // who it finds by name through Docker, if it does
	Unsure   bool                // its neighbours may have other hardware addresses than those that it has in mind
	OneTime  bool                // docker run --rm
	Memory   int64               // what its processes hold, each counted alone, without the files the kernel keeps for them
	Shared   int64               // the part of it that they share
	Making   int64               // what CRIU takes beside them in the machine while it makes them there
}

func (c *container) short() string { return c.ID[:12] }

type spec struct {
	Root   struct{ Path string }
	Mounts []struct {
		Destination, Type, Source string
	}
	Process struct {
		Capabilities struct{ Bounding []string }
	}
	Linux struct {
		MaskedPaths []string
		Namespaces  []struct{ Type, Path string }
	}
}

// examine reads all there is to know about a running container, and refuses what a move would break.
func examine(ctx context.Context, name string, copyShared bool) (*container, error) {
	i, err := inspect(ctx, name)
	if err != nil {
		return nil, err
	}
	if !i.State.Running || i.State.Paused || i.State.Restarting {
		return nil, fmt.Errorf("%s does not run, so there is nothing live to move", name)
	}
	h := i.HostConfig
	for _, no := range []struct {
		is  bool
		why string
	}{
		{h.Privileged, "it is privileged, so it may use anything of this host"},
		{len(h.Devices) > 0 || len(h.DeviceRequests) > 0, "it uses devices of this host"},
		{i.Config.Tty, "it has a terminal (docker run -t), whose other end is in this host's Docker"},
		{h.NetworkMode == "host" || strings.HasPrefix(h.NetworkMode, "container:"), "it shares its network with " + h.NetworkMode},
		{h.PidMode != "", "it shares its processes with " + h.PidMode},
		{h.IpcMode == "host" || strings.HasPrefix(h.IpcMode, "container:"), "it shares its memory segments with " + h.IpcMode},
		{h.UTSMode == "host", "it shares this host's name"},
	} {
		if no.is {
			return nil, fmt.Errorf("%s cannot move: %s", name, no.why)
		}
	}
	if !copyShared {
		if err := sharesFiles(ctx, i); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	c := &container{ID: i.ID, Name: strings.TrimPrefix(i.Name, "/"), PID: i.State.Pid, Restart: h.RestartPolicy, OneTime: h.AutoRemove}
	if err := c.readBundle(h.limits); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if err := c.readLinks(ctx); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	for network, on := range i.NetworkSettings.Networks {
		for n := range c.Links {
			if l := &c.Links[n]; l.ip() == on.IPAddress {
				l.Network, l.Names = network, slices.Concat(on.Aliases, on.DNSNames)
				slices.Sort(l.Names)
				l.Names = slices.Compact(l.Names)
			}
		}
	}
	if err := c.readNames(ctx, i); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if n, err := strconv.Atoi(i.Config.StopSignal); err == nil {
		c.Stop = n
	} else {
		c.Stop = int(unix.SignalNum("SIG" + strings.TrimPrefix(strings.ToUpper(i.Config.StopSignal), "SIG")))
	}
	public := map[int]bool{}
	for port := range i.Config.ExposedPorts {
		public[tcpPort(port)] = false
	}
	for port, bindings := range h.PortBindings {
		for _, b := range bindings {
			ip := net.ParseIP(b.HostIp)
			public[tcpPort(port)] = public[tcpPort(port)] || ip == nil || !ip.IsLoopback()
		}
	}
	for port, yes := range public {
		if port > 0 && yes {
			c.Ports = append(c.Ports, port)
		} else if port > 0 {
			c.Private = append(c.Private, port)
		}
	}
	c.Opened = maps.Clone(i.NetworkSettings.Ports)
	maps.DeleteFunc(c.Opened, func(_ string, at []binding) bool { return len(at) == 0 })
	c.Service = service(i.Config.Labels)

	slices.Sort(c.Ports)
	slices.Sort(c.Private)
	for fd := range 3 {
		to, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%d", c.PID, fd))
		if err != nil {
			return nil, err
		}
		c.Stdio = append(c.Stdio, to)
	}
	if err := c.tied(); err != nil {
		return nil, fmt.Errorf("%s cannot move: %w", name, err)
	}
	pids, err := c.processes()
	if err != nil {
		return nil, err
	}
	raw, _ := os.ReadFile(filepath.Join(cgroups, c.Cgroup, "memory.stat"))
	var own int64
	for _, line := range strings.Split(string(raw), "\n") {
		name, value, _ := strings.Cut(line, " ")
		n, _ := strconv.ParseInt(value, 10, 64)
		switch name {
		case "anon":
			own = n
		case "shmem":
			c.Shared = n
		}
	}
	alone, swapped := anonymous(pids)
	var out int64
	if raw, err := os.ReadFile(filepath.Join(cgroups, c.Cgroup, "memory.swap.current")); err == nil {
		out, _ = strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		c.Shared += max(0, out-swapped)
	}
	c.Memory = c.Shared + max(own, alone) + swapped
	c.Making = toMake(len(pids), mappings(pids))
	if c.Spec, err = roomier(c.Spec, c.Memory, max(0, alone-own)+max(0, swapped-out), c.Making); err != nil {
		return nil, err
	}
	return c, c.fits()
}

// fits says whether the kernel lets CRIU copy the container. CRIU holds every page of a process in memory until all of them are on their way, also
// those that were on this host's disk. If that is more than the container may have, the kernel ends the program, and it is the original that
// ends then. So this is asked before each round.
func (c *container) fits() error {
	own := filepath.Join(cgroups, c.Cgroup)
	number := func(at, name string) int64 { // 0 also for "max", and if there is no such file
		raw, _ := os.ReadFile(filepath.Join(at, name))
		n, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		return n
	}
	in := func(at string) map[string]int64 {
		stat := map[string]int64{}
		raw, _ := os.ReadFile(filepath.Join(at, "memory.stat"))
		for line := range strings.Lines(string(raw)) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
			stat[name], _ = strconv.ParseInt(value, 10, 64)
		}
		return stat
	}
	out := number(own, "memory.swap.current") - in(own)["swapcached"]
	if out <= 0 {
		return nil // it is all in memory already, and CRIU itself takes next to nothing
	}
	// The groups above it may have a limit too. What their other members have in swap stays there.
	for at := own; len(at) > len(cgroups); at = filepath.Dir(at) {
		stat := in(at)
		most, needs := number(at, "memory.max"), stat["anon"]+stat["shmem"]+stat["kernel"]-stat["slab_reclaimable"]+out+4<<20
		if most > 0 && needs > most {
			enough := needs>>20 + 1
			how := fmt.Sprintf("docker update --memory %dm --memory-swap %dm %s", enough, max(enough, (most+number(at, "memory.swap.max"))>>20), c.Name)
			if at != own {
				how = "the limit is in " + at
			}
			return fmt.Errorf("while %s is copied, all of its memory has to be in memory at once, and %s of it is in swap. That takes %s, and it may have %s. Beyond that the kernel would end it. So give it more first: %s", c.Name, size(out), size(needs), size(most), how)
		}
	}
	if free := available(); free > 0 && out > free*3/4 {
		return fmt.Errorf("while %s is copied, all of its memory has to be in memory at once, and %s of it is in swap. This host has only %s free", c.Name, size(out), size(free))
	}
	return nil
}

var cgroups = "/sys/fs/cgroup"

// available is how much memory this host can give without swapping, or 0.
func available() (kib int64) {
	raw, _ := os.ReadFile("/proc/meminfo")
	_, after, _ := strings.Cut(string(raw), "MemAvailable:")
	fmt.Sscan(after, &kib)
	return kib << 10
}

// roomier lets the container have more memory in the machine, if what it may have here is too little there. What a process still has in common
// with the one that it was forked from is there once here, and once for each of them there: that is what it holds more. And CRIU does its making
// within the same limit.
func roomier(spec []byte, holds, more, making int64) ([]byte, error) {
	var c map[string]any
	d := json.NewDecoder(bytes.NewReader(spec))
	d.UseNumber()
	if err := d.Decode(&c); err != nil {
		return nil, err
	}
	linux, _ := c["linux"].(map[string]any)
	resources, _ := linux["resources"].(map[string]any)
	memory, _ := resources["memory"].(map[string]any)
	most, _ := strconv.ParseInt(fmt.Sprint(memory["limit"]), 10, 64)
	both, _ := strconv.ParseInt(fmt.Sprint(memory["swap"]), 10, 64) // -1: as much as there is
	room := 4<<20 + making
	if most <= 0 || holds+room <= most {
		return spec, nil
	}
	most += more + room
	memory["limit"] = most
	if both > 0 {
		memory["swap"] = max(both, most)
	}
	return json.Marshal(c)
}

// anonymous is how much memory processes have for themselves, each counted on its own. What a process still has in common with the one that it
// was forked from, the kernel has only once. But each process is copied alone, so it is on its way, and in the machine, once for each.
// swapped is what more they have that is on this host's disk at the moment. It has to come along as well.
func anonymous(pids []int) (here, swapped int64) {
	for _, pid := range pids {
		raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		for name, sum := range map[string]*int64{"\nRssAnon:": &here, "\nVmSwap:": &swapped} {
			_, after, _ := strings.Cut(string(raw), name)
			var kib int64
			fmt.Sscan(after, &kib)
			*sum += kib << 10
		}
	}
	return here, swapped
}

// toMake is how much memory CRIU takes at most while it makes so many processes that have so many mappings together. Each begins as a copy of
// CRIU, which knows of all processes and all mappings, and all are there before the first one becomes what it was. So for each it is more, the
// more there are. This is measured, not derived, and has a quarter to spare.
func toMake(processes, mappings int) int64 {
	return int64(processes) * (1<<20 + int64(processes)*4<<10 + int64(mappings)*40)
}

// mappings counts the parts of the processes' address spaces.
func mappings(pids []int) (n int) {
	for _, pid := range pids {
		raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
		n += bytes.Count(raw, []byte("\n"))
	}
	return n
}

func tcpPort(name string) int {
	number, protocol, _ := strings.Cut(name, "/")
	port, err := strconv.Atoi(number)
	if err != nil || protocol != "tcp" {
		return 0
	}
	return port
}

// open takes hold of the container's trees. Its root file system is Docker's, and out of its reach. What an administrator
// mounted into it need not be: the container may write to the directory around it, and put a link in its place. So that has to
// be what the container sees at the same moment. Of a single file it is always taken what the container sees, because an
// editor on this host may have put a new one under the old name.
func (c *container) open() ([]mirror.Tree, error) {
	inside, err := mirror.Open(fmt.Sprintf("/proc/%d/root", c.PID))
	if err != nil {
		return nil, err
	}
	defer inside.Root.Close()
	root, err := mirror.Open(c.Sources[0])
	if err != nil {
		return nil, err
	}
	trees := []mirror.Tree{root}
	for i, source := range c.Sources[1:] {
		at := c.Trees[i+1].At
		fd, err := unix.Openat2(int(inside.Root.Fd()), at, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT})
		if err != nil {
			return nil, fmt.Errorf("%s in the container: %w", at, err)
		}
		seen := mirror.Tree{Name: source, Root: os.NewFile(uintptr(fd), source)}
		what, err := seen.Root.Stat()
		if err != nil {
			return nil, err
		}
		if what.IsDir() {
			// By its path on this host, because other things may be mounted below it in the container.
			seen.Root.Close()
			if seen, err = mirror.Open(source); err != nil {
				return nil, err
			}
			if here, err := seen.Root.Stat(); err != nil || !os.SameFile(what, here) {
				return nil, fmt.Errorf("the container's %s is not %s any more, from where it was mounted", at, source)
			}
		}
		trees = append(trees, seen)
	}
	return trees, nil
}

// overlap says whether two directories are the same, or one is in the other.
func overlap(a, b string) bool {
	in := func(a, b string) bool {
		rel, err := filepath.Rel(a, b)
		return err == nil && filepath.IsLocal(rel)
	}
	real := func(path string) string {
		if to, err := filepath.EvalSymlinks(path); err == nil {
			return to
		}
		return path
	}
	a, b = real(a), real(b)
	return in(a, b) || in(b, a)
}

// lends finds a running container that lives in this one's network (network_mode: service:NAME), or among its processes or in its memory
// segments. It would stay behind without them.
func (c *container) lends(ctx context.Context) error {
	var others []struct {
		ID    string `json:"Id"`
		Names []string
	}
	if err := engine(ctx, "GET", "/containers/json", nil, &others); err != nil {
		return err
	}
	names := map[string]bool{}
	for _, o := range others {
		for _, name := range o.Names {
			names[strings.TrimPrefix(name, "/")] = true
		}
	}
	for _, o := range others {
		i, err := inspect(ctx, o.ID)
		if errors.Is(err, errNotThere) {
			continue
		} else if err != nil {
			return err
		}
		for _, in := range []struct{ mode, where, what string }{
			{i.HostConfig.NetworkMode, "in its network", "one"},
			{i.HostConfig.PidMode, "among its processes", "them"},
			{i.HostConfig.IpcMode, "in its memory segments", "them"},
		} {
			// Docker takes a name before the beginning of a number.
			if of, ok := strings.CutPrefix(in.mode, "container:"); ok && (of == c.ID || of == c.Name || of != "" && strings.HasPrefix(c.ID, of) && !names[of]) {
				return fmt.Errorf("%s cannot move: the container %s is %s, and would stay behind without %s", c.Name, strings.TrimPrefix(i.Name, "/"), in.where, in.what)
			}
		}
	}
	return nil
}

// sharesFiles finds a running container that sees the same files, when one of the two may change them. After the move each
// would have a copy of its own, and neither would notice. The same goes for files that this one sees in two places.
func sharesFiles(ctx context.Context, i *inspected) error {
	for n, a := range i.Mounts {
		for _, b := range i.Mounts[:n] {
			if a.Source != "" && b.Source != "" && (a.RW || b.RW) && overlap(a.Source, b.Source) {
				return fmt.Errorf("%s and %s are the same files, and after the move each would be a copy of its own. If that is right, say --copy-shared", b.Destination, a.Destination)
			}
		}
	}
	var others []struct {
		ID     string `json:"Id"`
		Names  []string
		Mounts []mount
	}
	if err := engine(ctx, "GET", "/containers/json", nil, &others); err != nil {
		return err
	}
	for _, o := range others {
		for _, theirs := range o.Mounts {
			for _, ours := range i.Mounts {
				if o.ID != i.ID && ours.Source != "" && theirs.Source != "" && (ours.RW || theirs.RW) && overlap(ours.Source, theirs.Source) {
					return fmt.Errorf("it shares %s with the container %s, and after the move each would have its own copy. If that is right, say --copy-shared", ours.Destination, strings.TrimPrefix(strings.Join(o.Names, " "), "/"))
				}
			}
		}
	}
	return nil
}

// readNames notes the containers that this one finds by name. Docker offers that on the networks that users make, and says so
// by naming itself as the name server.
func (c *container) readNames(ctx context.Context, i *inspected) error {
	raw, err := os.ReadFile(i.ResolvConfPath)
	if err == nil && strings.Contains(string(raw), "127.0.0.11") {
		c.Names, err = c.neighbours(ctx)
		return err
	}
	return nil
}

// neighbours are the containers on the same networks now, this one included, by all names that Docker knows for them.
func (c *container) neighbours(ctx context.Context) (map[string][]string, error) {
	found := map[string][]string{}
	add := func(ip string, names ...string) {
		for _, name := range names {
			if name = strings.ToLower(name); ip != "" && !slices.Contains(found[name], ip) {
				found[name] = append(found[name], ip)
			}
		}
	}
	for _, l := range c.Links {
		add(l.ip(), l.Names...)
		var network struct{ Containers map[string]struct{} }
		if err := engine(ctx, "GET", "/networks/"+l.Network, nil, &network); err != nil && !errors.Is(err, errNotThere) {
			return nil, err
		}
		for id := range network.Containers {
			peer, err := inspect(ctx, id)
			if errors.Is(err, errNotThere) {
				continue
			}
			if err != nil {
				return nil, err
			}
			e := peer.on(l.Network)
			add(e.IPAddress, slices.Concat([]string{strings.TrimPrefix(peer.Name, "/"), peer.ID[:12]}, e.Aliases, e.DNSNames)...)
		}
	}
	for _, addresses := range found {
		slices.Sort(addresses)
	}
	return found, nil
}

func (c *container) readBundle(now limits) error {
	var found string
	for _, pattern := range []string{"/run/containerd/io.containerd.runtime.v2.task/*/", "/run/docker/containerd/daemon/io.containerd.runtime.v2.task/*/"} {
		if paths, _ := filepath.Glob(pattern + c.ID + "/config.json"); len(paths) > 0 {
			found = paths[0]
		}
	}
	if found == "" {
		return errors.New("its runtime bundle is not under /run/containerd or /run/docker")
	}
	raw, err := os.ReadFile(found)
	if err != nil {
		return err
	}
	var s spec
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	if raw, err = now.into(raw); err != nil {
		return err
	}
	places := map[string]string{}
	for _, ns := range s.Linux.Namespaces {
		if ns.Type == "user" {
			return errors.New("it runs in a user namespace, which this tool does not carry over yet")
		}
	}
	if slices.Contains(s.Process.Capabilities.Bounding, "CAP_NET_ADMIN") {
		return errors.New("it may change its own network (CAP_NET_ADMIN), and this tool does not carry such changes over")
	}
	root := s.Root.Path
	if !filepath.IsAbs(root) {
		root = filepath.Join(filepath.Dir(found), root)
	}
	c.Masked = s.Linux.MaskedPaths
	c.Trees, c.Sources = []wire.Tree{{At: "/"}}, []string{root}
	for _, m := range s.Mounts {
		if m.Type != "bind" {
			continue
		}
		st, err := os.Stat(m.Source)
		if err != nil {
			return err
		}
		if !st.IsDir() && !st.Mode().IsRegular() {
			return fmt.Errorf("%s is mounted into it, which is not a file or a directory but something of this host", m.Source)
		}
		// By where it is, and not by how it was asked for: /var/run is a link to /run in most images.
		at, err := c.mountedAt(m.Destination)
		if err != nil {
			return err
		}
		places[m.Destination] = at
		t := wire.Tree{At: at}
		var fs unix.Statfs_t
		if err := unix.Statfs(m.Source, &fs); err != nil {
			return err
		}
		if st.IsDir() && fs.Type == unix.TMPFS_MAGIC {
			t.Memory = max(1<<20, int64(fs.Blocks)*fs.Bsize)
		}
		c.Trees, c.Sources = append(c.Trees, t), append(c.Sources, m.Source)
	}
	if c.Spec, err = inPlace(raw, places); err != nil {
		return err
	}
	group, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", c.PID))
	if err != nil {
		return err
	}
	path, ok := strings.CutPrefix(strings.TrimSpace(string(group)), "0::")
	if !ok || strings.Contains(path, "\n") {
		return errors.New("this host uses cgroup v1, and only v2 is supported")
	}
	c.Cgroup = path
	return nil
}

// mountedAt says where in the container something is that was to be mounted there.
func (c *container) mountedAt(path string) (string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", c.PID))
	if err != nil {
		return "", err
	}
	at := map[string]string{} // of each mount, by its number
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) > 4 {
			at[f[0]] = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(f[4])
			if at[f[0]] == path {
				return path, nil
			}
		}
	}
	root, err := unix.Open(fmt.Sprintf("/proc/%d/root", c.PID), unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	defer unix.Close(root)
	fd, err := unix.Openat2(root, path, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT})
	if err != nil {
		return "", fmt.Errorf("%s in the container: %w", path, err)
	}
	defer unix.Close(fd)
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st); err != nil {
		return "", err
	}
	if found := at[fmt.Sprint(st.Mnt_id)]; found != "" && found != "/" {
		return found, nil
	}
	return "", fmt.Errorf("%s in the container is not what was mounted there", path)
}

// inPlace names the mounts in the runtime's description by where they are.
func inPlace(raw []byte, places map[string]string) ([]byte, error) {
	var c map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&c); err != nil {
		return nil, err
	}
	mounts, _ := c["mounts"].([]any)
	for _, m := range mounts {
		mount, _ := m.(map[string]any)
		to, _ := mount["destination"].(string)
		if at := places[to]; at != "" && mount["type"] == "bind" {
			mount["destination"] = at
		}
	}
	return json.Marshal(c)
}

type device struct {
	Index     int    `json:"ifindex"`
	Name      string `json:"ifname"`
	Peer      int    `json:"link_index"`
	Master    string
	MTU       int
	MAC       string `json:"address"`
	Addresses []struct {
		Family, Local, Scope string
		Prefix               int `json:"prefixlen"`
	} `json:"addr_info"`
}

func (c *container) inside(args ...string) []string {
	return append([]string{fmt.Sprintf("--net=/proc/%d/ns/net", c.PID), "ip"}, args...)
}

func (c *container) readLinks(ctx context.Context) error {
	var here, there []device
	var routes []struct{ Dst, Gateway, Dev, Protocol string }
	if err := run.JSON(ctx, &here, "ip", "-j", "addr"); err != nil {
		return err
	}
	if err := run.JSON(ctx, &there, "nsenter", c.inside("-j", "addr")...); err != nil {
		return err
	}
	if err := run.JSON(ctx, &routes, "nsenter", c.inside("-j", "-4", "route")...); err != nil {
		return err
	}
	byIndex, byName := map[int]device{}, map[string]device{}
	for _, d := range here {
		byIndex[d.Index], byName[d.Name] = d, d
	}
	for _, d := range there {
		if d.Name == "lo" || len(d.Addresses) == 0 {
			continue
		}
		veth := byIndex[d.Peer]
		bridge, ok := byName[veth.Master]
		if !ok {
			return fmt.Errorf("its interface %s is not on a bridge of this host", d.Name)
		}
		n := len(c.Links)
		l := link{Veth: veth.Name, Bridge: bridge.Name, BridgeMTU: bridge.MTU, Tunnel: fmt.Sprintf("tp%s%d", c.ID[:8], n)}
		l.Name, l.MAC, l.MTU = d.Name, d.MAC, min(d.MTU, innerMTU)
		// The tunnel's number comes from the container, so that two of them never share one.
		number, err := strconv.ParseUint(c.ID[:5], 16, 32)
		if err != nil {
			return err
		}
		l.VNI = int(number)<<4 | n
		for _, a := range d.Addresses {
			switch {
			case a.Family == "inet" && l.Address == "":
				l.Address = fmt.Sprintf("%s/%d", a.Local, a.Prefix)
			case a.Family == "inet":
				return fmt.Errorf("its interface %s has more than one address", d.Name)
			case a.Scope == "global":
				return fmt.Errorf("its interface %s has an IPv6 address, which this tool does not carry over yet", d.Name)
			}
		}
		if l.Address == "" {
			return fmt.Errorf("its interface %s has no IPv4 address", d.Name)
		}
		for _, r := range routes {
			if r.Dev == d.Name && (r.Gateway != "" || r.Protocol != "kernel") {
				l.Routes = append(l.Routes, wire.Route{To: r.Dst, Via: r.Gateway})
			}
		}
		_, subnet, err := net.ParseCIDR(l.Address)
		if err != nil {
			return err
		}
		for _, a := range bridge.Addresses {
			if a.Family == "inet" && subnet.Contains(net.ParseIP(a.Local)) {
				l.Gateway, l.GatewayMAC = a.Local, bridge.MAC
			}
		}
		c.Links = append(c.Links, l)
	}
	if len(c.Links) > 15 {
		return errors.New("it has more than 15 interfaces")
	}
	return nil
}

// processes lists the container's processes by its cgroup, which holds also those that docker exec or a health check added.
func (c *container) processes() ([]int, error) {
	var pids []int
	err := filepath.WalkDir(filepath.Join(cgroups, c.Cgroup), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.Name() != "cgroup.procs" {
			return err
		}
		raw, err := os.ReadFile(path)
		for _, f := range strings.Fields(string(raw)) {
			if pid, err := strconv.Atoi(f); err == nil {
				pids = append(pids, pid)
			}
		}
		return err
	})
	return pids, err
}

// tied looks for what a program can have open that CRIU does not know, or does not take. It would only say so when all else is copied and
// the program stands still. Docker's own seccomp profile forbids the first three, so they need a container that is less locked up than usual.
func (c *container) tied() error {
	pids, err := c.processes()
	if err != nil {
		return err
	}
	for _, pid := range pids {
		if err := tied(pid); err != nil {
			return err
		}
	}
	return nil
}

// ghosts is how large a file may be that a program has open although it was deleted.
const ghosts = 1 << 30

func tied(pid int) error {
	if exe, err := os.Open(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		head := make([]byte, 5) // of an ELF file. The last one says for how many bits it is
		io.ReadFull(exe, head)
		exe.Close()
		if string(head) == "\x7fELF\x01" {
			return fmt.Errorf("process %d is a 32-bit program. The kernel of a virtax machine lacks what CRIU needs to let such a one go on (its vDSO)", pid)
		}
	}
	at := fmt.Sprintf("/proc/%d/fd/", pid)
	list, _ := os.ReadDir(at) // or it has ended meanwhile
	for _, d := range list {
		what, _ := os.Readlink(at + d.Name())
		switch what {
		case "anon_inode:[io_uring]", "anon_inode:[userfaultfd]", "anon_inode:[perf_event]":
			return fmt.Errorf("process %d uses %s of this host's kernel, and what is in there cannot be carried over", pid, strings.Trim(what[len("anon_inode:"):], "[]"))
		}
		var st unix.Stat_t
		if file, deleted := strings.CutSuffix(what, " (deleted)"); deleted && !strings.HasPrefix(what, "/memfd:") && unix.Stat(at+d.Name(), &st) == nil &&
			st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink == 0 && st.Blocks*512 > ghosts {
			return fmt.Errorf("process %d still has %s open, which was deleted and holds %s. That goes across while the program stands still, and no more than %s of it", pid, file, size(st.Blocks*512), size(ghosts))
		}
	}
	return nil
}

// strangers are processes in the container that did not come from its first process. A checkpoint cannot hold them.
func (c *container) strangers() ([]string, error) {
	pids, err := c.processes()
	if err != nil {
		return nil, err
	}
	parent := map[int]int{}
	for _, pid := range pids {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue // it ended
		}
		// The name is in brackets and may hold anything, brackets included.
		rest := string(raw[strings.LastIndexByte(string(raw), ')')+1:])
		if f := strings.Fields(rest); len(f) > 1 {
			parent[pid], _ = strconv.Atoi(f[1])
		}
	}
	var found []string
	for pid := range parent {
		up := pid
		for up != c.PID && up != 0 {
			next, ok := parent[up]
			if !ok {
				break
			}
			up = next
		}
		if up != c.PID {
			raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
			found = append(found, strings.TrimSpace(strings.ReplaceAll(string(raw), "\x00", " ")))
		}
	}
	return found, nil
}

// mapped lists the files that some process can write through a shared mapping. Such writes change no time stamp. It asks for the file
// itself and not for its name: that can be one of several, or be gone while another one is still there.
func (c *container) mapped() (map[mirror.Inode]bool, error) {
	pids, err := c.processes()
	if err != nil {
		return nil, err
	}
	found := map[mirror.Inode]bool{}
	for _, pid := range pids {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			f := strings.SplitN(line, " ", 6)
			if len(f) < 6 || len(f[1]) < 4 || f[1][1] != 'w' || f[1][3] != 's' {
				continue
			}
			from, to, _ := strings.Cut(f[0], "-")
			var st unix.Stat_t
			err := unix.Stat(fmt.Sprintf("/proc/%d/map_files/%s-%s", pid, strings.TrimLeft(from, "0"), strings.TrimLeft(to, "0")), &st)
			if err == unix.ENOENT { // it is mapped elsewhere by now, or together with what was next to it
				err = unix.Stat(fmt.Sprintf("/proc/%d/root%s", pid, strings.TrimLeft(f[5], " ")), &st)
			}
			if err == nil {
				found[mirror.Inode{Dev: uint64(st.Dev), Ino: st.Ino}] = true
			} else if err != unix.ENOENT && err != unix.ESRCH && err != unix.ENOTDIR { // it has just given that up. If it was there for long, another look has found it
				return nil, fmt.Errorf("a file that process %d can write through its memory: %w", pid, err)
			}
		}
	}
	return found, nil
}

// settle waits until everything the container has written to its connections is acknowledged, but not longer than most.
func (c *container) settle(most time.Duration) {
	for end := time.Now().Add(most); time.Now().Before(end); time.Sleep(500 * time.Microsecond) {
		if _, _, unacknowledged, err := c.connections(); err != nil || unacknowledged == 0 {
			return
		}
	}
}
