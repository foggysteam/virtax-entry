package land

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/ckpt"
	"transplant/internal/mirror"
	"transplant/internal/run"
	"transplant/internal/tcp"
	"transplant/internal/wire"
)

// state is what the agent has to know again after a restart, in a fork, or in a machine started from a point.
type state struct {
	wire.Prepare
	AppArmor bool
	Missing  []string
	Released bool
	Fork     bool
	Left     bool        // it is to have a network of its own here, and not to need the old host any more
	Alone    bool        // and it has that
	Also     []int       // those of its ports that only openAlso made answer at this machine's own address
	Waiting  []wire.Ends // connections on which the other side spoke last before the move
}

type agent struct {
	mu      sync.Mutex
	state   *state
	unsaved bool // the state here is not the one on the disk yet
	pages   map[int]chan error
	ports   map[int]net.Listener
	direct  direct
	self    atomic.Pointer[string] // the address that it takes for its own
	anew    sync.RWMutex           // held while the container's network is made anew. Whoever comes straight here waits for that
	network atomic.Pointer[oneNet]
	refused atomic.Int64 // when it was last said that a client was turned away
	names   []io.Closer
	known   atomic.Pointer[map[string][]string] // the containers that it finds by name, and where
	left    *state                              // of a copy whose machine ended before it was released
	down    bool                                // the container could not be started again, and somebody goes on trying
	leapt   time.Duration                       // up to which leap of the clock its connections are right
	late    int                                 // how often they could not be put right
	next    time.Time                           // and when that is tried again
	disks   disks
	warmth
}

func at(parts ...string) string { return filepath.Join(append([]string{base}, parts...)...) }
func images(round int) string   { return at("images", strconv.Itoa(round)) }

// Agent serves the mover until it is killed.
func Agent() error {
	a := &agent{pages: map[int]chan error{}, ports: map[int]net.Listener{}, disks: disks{}}
	if s, err := known(); err == nil {
		runs := containerPID() > 0
		if !runs && !s.Released {
			a.left = s
		} else if s.Name != "" {
			a.state = s
			a.mu.Lock()
			if runs {
				os.WriteFile(s.freezer(), []byte("0"), 0) // the agent before this one may have been killed while it held the container, see frozen
				err = a.answerNames()
			} else {
				err = a.begin(context.Background())
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "transplant:", err)
			}
			if s.Released {
				a.openPorts()
				go a.warmth.giveBack()
			}
			a.mu.Unlock()
		}
	}
	listener, err := net.Listen("tcp4", fmt.Sprintf(":%d", wire.Port))
	if err != nil {
		return err
	}
	a.leapt = leap()
	go a.watch()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		go a.serve(conn.(*net.TCPConn))
	}
}

func (a *agent) save() error {
	a.unsaved = false
	raw, err := json.Marshal(a.state)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(at("state.json.new"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(at("state.json.new"), at("state.json")); err != nil {
		return err
	}
	dir, err := os.Open(base)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (a *agent) serve(conn *net.TCPConn) {
	defer func() { conn.Close() }()
	var q wire.Request
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	token, terr := os.ReadFile(at("token"))
	if plain, err := wire.Accept(conn, string(token)); err != nil {
		return
	} else {
		conn = plain
	}
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err := wire.Read(conn, &q); err != nil {
		return
	}
	conn.SetReadDeadline(time.Time{})
	if terr != nil || len(token) < 32 || subtle.ConstantTimeCompare(token, []byte(q.Token)) != 1 {
		wire.Write(conn, wire.Reply{Error: "wrong token"})
		return
	}
	if q.Op == "pages" {
		a.takePages(conn, q)
		return
	}
	result, err := a.do(conn, q)
	reply := wire.Reply{}
	if err != nil {
		reply.Error = err.Error()
	} else if result != nil {
		reply.Result, _ = json.Marshal(result)
	}
	wire.Write(conn, reply)
}

// takePages gives the connection to CRIU. Nothing may be written to it afterwards: the CRIU on the other side would read it.
func (a *agent) takePages(conn *net.TCPConn, q wire.Request) {
	args, err := decode[wire.Pages](q.Args)
	if err != nil {
		wire.Write(conn, wire.Reply{Error: err.Error()})
		return
	}
	done := make(chan error, 1)
	a.mu.Lock()
	if a.state == nil {
		a.mu.Unlock()
		wire.Write(conn, wire.Reply{Error: "memory before prepare"})
		return
	}
	a.pages[args.Round] = done
	cgroup := a.state.Cgroup
	a.mu.Unlock()
	done <- pageServer(conn, args.Round, cgroup, func() error { return wire.Write(conn, wire.Reply{}) })
}

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}

func (a *agent) do(conn *net.TCPConn, q wire.Request) (any, error) {
	ctx := context.Background()
	ready := func() error { return wire.Write(conn, wire.Reply{}) }
	a.mu.Lock()
	s := a.state
	orders := []string{"status", "release", "idle", "connections", "settle", "names", "clients", "open", "close", "only", "shut", "leave"}
	if s != nil && s.Left {
		orders = []string{"status", "leave"}
	}
	over := s != nil && s.Released && !slices.Contains(orders, q.Op)
	a.mu.Unlock()
	if over {
		return nil, errors.New("the container lives here now, and this machine takes no more orders")
	}
	switch q.Op {
	case "hello":
		args, err := decode[wire.Hello](q.Args)
		if err != nil {
			return nil, err
		}
		return hello(args)
	case "prepare":
		args, err := decode[wire.Prepare](q.Args)
		if err != nil {
			return nil, err
		}
		return nil, a.prepare(ctx, args)
	case "files":
		args, err := decode[wire.Files](q.Args)
		if err != nil {
			return nil, err
		}
		roots, err := a.roots(args)
		if err != nil {
			return nil, err
		}
		if err := ready(); err != nil {
			return nil, err
		}
		return nil, mirror.Receive(conn, roots)
	case "pages-done":
		args, err := decode[wire.Pages](q.Args)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		done := a.pages[args.Round]
		a.mu.Unlock()
		if done == nil {
			return nil, fmt.Errorf("no pages came for round %d", args.Round)
		}
		select {
		case err := <-done:
			return nil, err
		case <-time.After(20 * time.Second):
			return nil, errors.New("the page server does not finish")
		}
	case "sync":
		return nil, toDisk()
	case "warm":
		args, err := decode[wire.Warm](q.Args)
		if err != nil {
			return nil, err
		}
		a.warmth.gather(args.Bytes, args.Leave, args.Need)
		return nil, nil
	case "spend":
		args, err := decode[wire.Warm](q.Args)
		if err != nil {
			return nil, err
		}
		a.warmth.spend(args.Bytes)
		return nil, nil
	case "restore":
		args, err := decode[wire.Restore](q.Args)
		if err != nil {
			return nil, err
		}
		return a.restore(ctx, args)
	case "release":
		args, err := decode[wire.Which](q.Args)
		if err != nil {
			return nil, err
		}
		return nil, a.release(ctx, args)
	case "fork":
		args, err := decode[wire.Which](q.Args)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		return nil, a.startFork(ctx, args)
	case "status":
		return a.status(ctx)
	case "names":
		args, err := decode[map[string][]string](q.Args)
		if err != nil {
			return nil, err
		}
		return nil, a.rename(ctx, args)
	case "idle", "connections", "settle", "clients", "open", "close", "only", "shut", "leave":
		a.mu.Lock()
		defer a.mu.Unlock()
		if q.Op == "leave" { // also when the program has just ended, and is to start again
			return nil, a.leave(ctx)
		}
		if a.state == nil || containerPID() == 0 {
			return nil, errors.New("no container runs here")
		}
		switch q.Op {
		case "idle":
			return a.idle(ctx)
		case "connections":
			return a.connections()
		case "clients":
			return a.clients()
		case "open", "close", "only":
			args, err := decode[[]int](q.Args)
			if err != nil {
				return nil, err
			}
			if q.Op == "close" {
				return nil, a.closeAgain(args)
			}
			if q.Op == "only" { // those that somebody opened since, or before a point, and closed again
				if err := a.closeAgain(slices.DeleteFunc(slices.Clone(a.state.Also), func(p int) bool { return slices.Contains(args, p) })); err != nil {
					return nil, err
				}
			}
			return nil, a.openAlso(args)
		case "shut":
			a.shutPorts()
			return nil, nil
		}
		args, err := decode[[]tcp.Connection](q.Args)
		if err != nil {
			return nil, err
		}
		// Whoever came straight here is told that it is over. What was said to them since the point is not known any more. The others wait
		// until it is sure that this machine goes on: see mover.letIn.
		a.shutPorts()
		return a.settle(args)
	}
	return nil, fmt.Errorf("unknown request %q", q.Op)
}

func hello(args wire.Hello) (*wire.Host, error) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return nil, err
	}
	h := &wire.Host{Kernel: unix.ByteSliceToString(u.Release[:])}
	lsm, _ := os.ReadFile("/sys/kernel/security/lsm")
	h.AppArmor = strings.Contains(string(lsm), "apparmor")
	for _, path := range args.Masked {
		if _, err := os.Lstat(path); err != nil {
			h.Missing = append(h.Missing, path)
		}
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(base, &fs); err != nil {
		return nil, err
	}
	h.Disk = int64(fs.Bavail) * fs.Bsize
	h.Memory = meminfo("MemAvailable")
	h.Lacks = run.Lacks(args.CPU, run.CPU())
	return h, nil
}

// used is how much a file system holds.
func used(path string) int64 {
	var fs unix.Statfs_t
	if unix.Statfs(path, &fs) != nil {
		return 0
	}
	return int64(fs.Blocks-fs.Bfree) * fs.Bsize
}

func meminfo(name string) int64 {
	info, _ := os.ReadFile("/proc/meminfo")
	for _, line := range strings.Split(string(info), "\n") {
		if f := strings.Fields(line); len(f) > 1 && f[0] == name+":" {
			kib, _ := strconv.ParseInt(f[1], 10, 64)
			return kib << 10
		}
	}
	return 0
}

// toDisk returns when all the container's files are on the machine's disk. What the container had made sure of on the old
// host, such as a database its last transaction, has to be as sure here before anybody may rely on this copy.
func toDisk() error {
	dir, err := os.Open(base)
	if err != nil {
		return err
	}
	defer dir.Close()
	return unix.Syncfs(int(dir.Fd()))
}

func (a *agent) roots(args wire.Files) ([]string, error) {
	if args.Images {
		return []string{images(args.Round)}, os.MkdirAll(images(args.Round), 0o700)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil {
		return nil, errors.New("files before prepare")
	}
	var roots []string
	for i := range a.state.Trees {
		roots = append(roots, tree(i))
	}
	return roots, nil
}

func tree(i int) string {
	if i == 0 {
		return at("rootfs")
	}
	return at("binds", strconv.Itoa(i))
}

// pageServer hands the connection to CRIU, which writes the memory pages that arrive on it straight into the image files.
func pageServer(conn *net.TCPConn, round int, cgroup string, ready func() error) error {
	dir := images(round)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Shared memory goes into files that will be the shared memory itself.
	if err := os.Symlink("../../shmem", filepath.Join(dir, "shmem")); err != nil {
		return err
	}
	file, err := conn.File()
	if err != nil {
		return err
	}
	defer file.Close()
	if err := ready(); err != nil {
		return err
	}
	if err := unix.SetNonblock(int(file.Fd()), false); err != nil {
		return err
	}
	args := []string{"page-server", "--images-dir", dir, "--ps-socket", "3", "-v2", "-o", "page-server.log"}
	if round > 0 {
		// A page that came again is cut out of the earlier rounds, so all of them together are not larger than the container.
		args = append(args, "--prev-images-dir", fmt.Sprintf("../%d", round-1), "--auto-dedup")
	}
	cmd := exec.Command("criu", args...)
	cmd.Env = append(os.Environ(), "CRIU_SHMEM_CGROUP="+filepath.Join("/sys/fs/cgroup", cgroup))
	cmd.ExtraFiles = []*os.File{file}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("criu page-server: %w: %s%s", err, out, errorsIn(filepath.Join(dir, "page-server.log")))
	}
	return nil
}

// errorsIn picks the lines out of a CRIU log that say why it failed.
func errorsIn(log string) string {
	raw, _ := os.ReadFile(log)
	var found []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "Error") {
			found = append(found, line)
		}
	}
	return "\n" + strings.Join(found[max(0, len(found)-8):], "\n")
}

func (a *agent) restore(ctx context.Context, args wire.Restore) (*wire.Restored, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil {
		return nil, errors.New("restore before prepare")
	}
	dir, began := images(args.Round), time.Now()
	stdio, _ := json.Marshal(args.Stdio)
	if err := os.WriteFile(filepath.Join(dir, "descriptors.json"), stdio, 0o600); err != nil {
		return nil, err
	}
	missing := map[string]bool{}
	for _, path := range a.state.Missing {
		missing[path] = true
	}
	changed, err := ckpt.Fit(dir, a.state.AppArmor, missing)
	if err != nil {
		return nil, err
	}
	want, err := ckpt.Processes(dir)
	if err != nil {
		return nil, err
	}
	a.state.Waiting = args.Waiting
	defer a.warmth.feed(func() int64 { return meminfo("MemFree") })()
	victim("0") // CRIU does not set a score of 0, which most containers have: they would inherit the agent's
	r := &wire.Restored{Changed: changed, FitMS: time.Since(began).Milliseconds()}
	began = time.Now()
	synced := make(chan error, 1)
	go func() { synced <- toDisk() }()
	os.RemoveAll(at("work"))
	crashed := crashes()
	words := []string{"--log", at("runc.log"), "restore", "--detach", "--bundle", at("bundle"),
		"--image-path", dir, "--work-path", at("work"), "--pid-file", pidFile, "--tcp-established", "--ext-unix-sk", "--file-locks",
		"--manage-cgroups-mode", "soft"}
	if free, images := meminfo("MemAvailable")+a.warmth.held(), used(at("images")); free < images+images/16+64<<20+args.Making {
		// There is no room for the checkpoint and the processes at once. So each page is freed when it is copied, which takes longer.
		words = append(words, "--auto-dedup")
	}
	cmd := exec.CommandContext(ctx, "runc", append(words, a.state.Name)...)
	os.Remove(at("runc.log"))
	// The container's output becomes the machine's own: vx machine logs shows it.
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		said, _ := os.ReadFile(at("runc.log"))
		return nil, fmt.Errorf("runc restore: %w: %s%s", err, run.Tail(string(said), 3), errorsIn(at("work", "restore.log")))
	}
	r.RestoreMS = time.Since(began).Milliseconds()
	dropShmem() // only the names: what the processes have mapped is theirs now
	if err := deliver(args.Unread); err != nil {
		fmt.Fprintln(os.Stderr, "transplant: datagrams that were not read:", err)
	}
	if more, err := ckpt.Waiting(dir); err != nil {
		fmt.Fprintln(os.Stderr, "transplant: whether a client waits for an answer:", err)
	} else {
		a.state.Waiting = append(a.state.Waiting, more...)
	}
	if err := <-synced; err != nil {
		return nil, err
	}
	r.DiskMS = time.Since(began).Milliseconds() - r.RestoreMS
	pids, err := processes(a.state.Cgroup)
	if err != nil {
		return nil, err
	}
	// All of them were restored, or CRIU would have failed. A helper may have done its work and ended since. But the first process
	// has to be there, and none may have crashed, as one does that cannot bear this kernel or processor.
	if first, _ := os.ReadFile(pidFile); !slices.Contains(pids, strings.TrimSpace(string(first))) {
		return nil, errors.New("the container's first process ended as soon as it ran here")
	}
	if what := crashed(); what != "" {
		return nil, fmt.Errorf("a process crashed as soon as it ran here: %s", what)
	}
	if r.Processes = len(pids); r.Processes < want {
		r.Changed = append(r.Changed, fmt.Sprintf("%d of its %d processes had finished and ended", want-r.Processes, want))
	}
	return r, nil
}

// crashes watches the kernel's log. What it returns says which process was ended by a signal such as SIGSEGV since then.
func crashes() func() string {
	log, err := unix.Open("/dev/kmsg", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return func() string { return "" }
	}
	unix.Seek(log, 0, unix.SEEK_END)
	const setting = "/proc/sys/kernel/print-fatal-signals"
	os.WriteFile(setting, []byte("1"), 0)
	return func() (what string) {
		defer unix.Close(log)
		os.WriteFile(setting, []byte("0"), 0)
		for line := make([]byte, 8192); ; {
			n, err := unix.Read(log, line)
			if err == unix.EPIPE || err == unix.EINTR { // lines were lost, and the next one is there
				continue
			}
			if err != nil || n <= 0 {
				return what
			}
			_, text, _ := strings.Cut(string(line[:n]), ";")
			text, _, _ = strings.Cut(text, "\n")
			if strings.Contains(text, "fatal signal") || what != "" && strings.Contains(text, "Comm:") {
				what = strings.TrimSpace(what + " " + text)
			}
		}
	}
}

func processes(cgroup string) ([]string, error) {
	var pids []string
	err := filepath.WalkDir(filepath.Join("/sys/fs/cgroup", cgroup), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.Name() != "cgroup.procs" {
			return err
		}
		raw, err := os.ReadFile(path)
		pids = append(pids, strings.Fields(string(raw))...)
		return err
	})
	return pids, err
}

// disks keeps in mind when each disk was last seen to have finished something, or to have nothing to do.
type disks map[string]struct {
	finished string
	at       time.Time
}

// stuck says for how long there is a disk that finishes nothing, although it was asked to.
func (d disks) stuck(diskstats string, now time.Time) (longest time.Duration) {
	for line := range strings.Lines(diskstats) {
		f := strings.Fields(line)
		if len(f) < 12 {
			continue
		}
		name, finished, waiting := f[2], f[3]+" "+f[7], f[11]
		last := d[name]
		if waiting == "0" || finished != last.finished {
			last.finished, last.at = finished, now
			d[name] = last
		}
		longest = max(longest, now.Sub(last.at))
	}
	return longest
}

func (a *agent) status(ctx context.Context) (*wire.Status, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &wire.Status{}
	if raw, err := os.ReadFile("/proc/diskstats"); err == nil {
		s.Stuck = a.disks.stuck(string(raw), time.Now())
	}
	if a.state != nil {
		s.Move, s.Name, s.Released, s.Fork, s.PID = a.state.Move, a.state.Name, a.state.Released, a.state.Fork, containerPID()
		s.Running = s.PID > 0 && unix.Kill(s.PID, 0) == nil
	}
	return s, nil
}

// disconnect takes the container's network away, and with it the place where its questions about names are answered.
func (a *agent) disconnect(ctx context.Context) {
	for _, l := range a.names {
		l.Close()
	}
	a.names = nil
	for _, n := range a.state.Nets {
		// By name: a namespace goes away in its own time, and until then the tunnel's number is taken.
		run.Out(ctx, "ip", "-n", netns, "link", "del", n.Name)
	}
	run.Out(ctx, "ip", "netns", "del", netns)
}

func unmount() {
	for i := 1; i < 256; i++ {
		if unix.Unmount(tree(i), unix.MNT_DETACH) != nil {
			if _, err := os.Lstat(tree(i)); err != nil {
				break
			}
		}
	}
	unix.Unmount(at("binds"), unix.MNT_DETACH)
	unix.Unmount(at("images"), unix.MNT_DETACH)
}

func dropShmem() {
	files, _ := filepath.Glob(at("shmem", "*"))
	for _, name := range files {
		os.Remove(name)
	}
	unix.Unmount(at("shmem"), unix.MNT_DETACH)
}

func clean() error {
	unmount()
	dropShmem()
	for _, dir := range []string{"rootfs", "binds", "images", "shmem", "bundle", "work"} {
		if err := os.RemoveAll(at(dir)); err != nil {
			return err
		}
	}
	return nil
}

// copyBoth joins two connections until both ways have ended. An orderly end of one way is one on the other side too, and a
// reset is a reset: whoever sends something would take an orderly end for the end of all that there was.
func copyBoth(a, b net.Conn) {
	done := make(chan struct{}, 2)
	one := func(to, from net.Conn) {
		if _, err := io.Copy(to, from); err != nil {
			for _, c := range []net.Conn{a, b} {
				if t, ok := c.(*net.TCPConn); ok {
					t.SetLinger(0)
				}
				c.Close()
			}
		} else if t, ok := to.(*net.TCPConn); ok {
			t.CloseWrite()
		}
		done <- struct{}{}
	}
	go one(a, b)
	go one(b, a)
	<-done
	<-done
	a.Close()
	b.Close()
}
