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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/ckpt"
	"transplant/internal/mirror"
	"transplant/internal/run"
	"transplant/internal/wire"
)

// state is what the agent has to know again after a restart, in a fork, or in a machine started from a point.
type state struct {
	wire.Prepare
	AppArmor bool
	Missing  []string
	Released bool
	Fork     bool
}

type agent struct {
	mu    sync.Mutex
	state *state
	pages map[int]chan error
	ports map[int]net.Listener
	names []io.Closer
}

func at(parts ...string) string { return filepath.Join(append([]string{base}, parts...)...) }
func images(round int) string   { return at("images", strconv.Itoa(round)) }

// Agent serves the mover until it is killed.
func Agent() error {
	a := &agent{pages: map[int]chan error{}, ports: map[int]net.Listener{}}
	if raw, err := os.ReadFile(at("state.json")); err == nil {
		var s state
		runs := containerPID() > 0
		if json.Unmarshal(raw, &s) == nil && (runs || s.Released) {
			a.state = &s
			if runs {
				err = a.answerNames()
			} else {
				err = a.startAgain(context.Background())
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "transplant:", err)
			}
			if s.Released {
				a.openPorts()
			}
		}
	}
	listener, err := net.Listen("tcp4", fmt.Sprintf(":%d", wire.Port))
	if err != nil {
		return err
	}
	go a.watchForFork()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		go a.serve(conn.(*net.TCPConn))
	}
}

func (a *agent) save() error {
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
	defer conn.Close()
	var q wire.Request
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err := wire.Read(conn, &q); err != nil {
		return
	}
	conn.SetReadDeadline(time.Time{})
	token, err := os.ReadFile(at("token"))
	if err != nil || len(token) < 32 || subtle.ConstantTimeCompare(token, []byte(q.Token)) != 1 {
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
	a.pages[args.Round] = done
	a.mu.Unlock()
	done <- pageServer(conn, args.Round, func() error { return wire.Write(conn, wire.Reply{}) })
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
	over := s != nil && s.Released && q.Op != "status" && q.Op != "release" && !(q.Op == "drop" && s.Keep && !s.Fork)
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
		return nil, warm(args.Bytes)
	case "restore":
		args, err := decode[wire.Restore](q.Args)
		if err != nil {
			return nil, err
		}
		return a.restore(ctx, args)
	case "release":
		return nil, a.release(ctx)
	case "drop":
		return nil, a.drop(ctx)
	case "status":
		return a.status(ctx)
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
	return h, nil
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

// warm touches free memory and gives it back. A new machine has to fetch each page from its host the first time it uses
// it, and that is better done now than during the restore, while the container stands still.
func warm(bytes int64) error {
	bytes = min(bytes, meminfo("MemFree")-128<<20) &^ (1<<20 - 1)
	if bytes <= 0 {
		return nil
	}
	b, err := unix.Mmap(-1, 0, int(bytes), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		return err
	}
	defer unix.Munmap(b)
	const part = 32 << 20
	var next atomic.Int64
	var all sync.WaitGroup
	for range runtime.NumCPU() {
		all.Go(func() {
			for {
				at := next.Add(part) - part
				if at >= bytes || unix.Madvise(b[at:min(at+part, bytes)], unix.MADV_POPULATE_WRITE) != nil {
					return
				}
			}
		})
	}
	all.Wait()
	return nil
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
func pageServer(conn *net.TCPConn, round int, ready func() error) error {
	dir := images(round)
	if err := os.MkdirAll(dir, 0o700); err != nil {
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
	r := &wire.Restored{Changed: changed, FitMS: time.Since(began).Milliseconds()}
	began = time.Now()
	synced := make(chan error, 1)
	go func() { synced <- toDisk() }()
	os.RemoveAll(at("work"))
	cmd := exec.CommandContext(ctx, "runc", "--log", at("runc.log"), "restore", "--detach", "--bundle", at("bundle"),
		"--image-path", dir, "--work-path", at("work"), "--pid-file", pidFile, "--tcp-established", "--ext-unix-sk", "--file-locks",
		"--manage-cgroups-mode", "soft", a.state.Name)
	os.Remove(at("runc.log"))
	// The container's output becomes the machine's own: vx machine logs shows it.
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		said, _ := os.ReadFile(at("runc.log"))
		return nil, fmt.Errorf("runc restore: %w: %s%s", err, run.Tail(string(said), 3), errorsIn(at("work", "restore.log")))
	}
	r.RestoreMS = time.Since(began).Milliseconds()
	if err := <-synced; err != nil {
		return nil, err
	}
	pids, err := processes(a.state.Cgroup)
	if err != nil {
		return nil, err
	}
	// Threads and short-lived helpers come and go, but nothing has run long enough here to end by itself.
	if r.Processes = len(pids); r.Processes < want {
		return nil, fmt.Errorf("the checkpoint holds %d processes, and %d run here", want, r.Processes)
	}
	return r, nil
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

func (a *agent) status(ctx context.Context) (*wire.Status, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &wire.Status{}
	if a.state != nil {
		s.Name, s.Released, s.Fork, s.PID = a.state.Name, a.state.Released, a.state.Fork, containerPID()
		s.Running = s.PID > 0 && unix.Kill(s.PID, 0) == nil
	}
	return s, nil
}

// drop removes the copy. The mover asks for it when it gives a move up in a machine it did not make itself.
func (a *agent) drop(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil {
		return nil
	}
	os.Remove(pidFile) // first: the machine must not end with the copy
	run.Out(ctx, "runc", "delete", "--force", a.state.Name)
	a.stopNames()
	a.disconnect(ctx)
	for port, l := range a.ports {
		l.Close()
		delete(a.ports, port)
	}
	a.state = nil
	os.Remove(at("state.json"))
	return clean()
}

// disconnect takes the container's network away.
func (a *agent) disconnect(ctx context.Context) {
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

func clean() error {
	unmount()
	for _, dir := range []string{"rootfs", "binds", "images", "bundle", "work"} {
		if err := os.RemoveAll(at(dir)); err != nil {
			return err
		}
	}
	return nil
}

func copyBoth(a, b net.Conn) {
	done := make(chan struct{}, 2)
	one := func(to, from net.Conn) {
		io.Copy(to, from)
		if t, ok := to.(*net.TCPConn); ok {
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
