package mover

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"

	"transplant/internal/wire"
)

func TestOverlap(t *testing.T) {
	dir := t.TempDir()
	app, link := filepath.Join(dir, "app"), filepath.Join(dir, "link")
	if err := os.MkdirAll(filepath.Join(app, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(app, link); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		a, b string
		is   bool
	}{
		{app, app, true}, {app, app + "/data", true}, {app + "/data", app, true}, {link + "/data", app, true},
		{app, app + "le", false}, {app + "/data", app + "/other", false},
	} {
		if got := overlap(x.a, x.b); got != x.is {
			t.Errorf("%s and %s: %v", x.a, x.b, got)
		}
	}
}

// What CRIU does not know is found before anything is copied, and what it knows is no reason to refuse.
func TestTied(t *testing.T) {
	known, err := unix.Eventfd(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(known)
	if err := tied(os.Getpid()); err != nil {
		t.Fatal(err)
	}
	var params [120]byte
	fd, _, no := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&params)), 0)
	if no != 0 {
		if os.Getenv("GITHUB_ACTIONS") != "" {
			t.Fatal(no)
		}
		t.Skip("no io_uring here: ", no)
	}
	defer unix.Close(int(fd))
	if err := tied(os.Getpid()); err == nil || !strings.Contains(err.Error(), "io_uring") {
		t.Errorf("a program with io_uring: %v", err)
	}
}

// A round of the memory's copy may not hold the program for long, and it is over when nobody traces the program any more.
func TestTraced(t *testing.T) {
	runtime.LockOSThread() // only the thread that traces it can let it go
	defer runtime.UnlockOSThread()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	if err := cmd.Start(); err != nil {
		t.Skip("nobody may trace here: ", err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	var how unix.WaitStatus
	if _, err := unix.Wait4(cmd.Process.Pid, &how, 0, nil); err != nil || !how.Stopped() {
		t.Fatal("it did not stop at its start:", err)
	}
	if !traced(cmd.Process.Pid) {
		t.Error("it is held, and nobody sees it")
	}
	if err := unix.PtraceDetach(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if traced(cmd.Process.Pid) || traced(1<<30) {
		t.Error("nobody holds it any more")
	}
}

// A deleted file that a program still has open goes across during the pause, and CRIU takes no large ones.
func TestTiedToADeletedFile(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "large")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Fallocate(int(f.Fd()), 0, 0, ghosts+1<<20); err != nil {
		t.Skip("no room for a large file here: ", err)
	}
	if err := tied(os.Getpid()); err != nil {
		t.Error("it is not deleted:", err)
	}
	os.Remove(f.Name())
	if err := tied(os.Getpid()); err == nil || !strings.Contains(err.Error(), f.Name()+" open, which was deleted") {
		t.Errorf("a large file that was deleted: %v", err)
	}
	if err := f.Truncate(1 << 20); err != nil {
		t.Fatal(err)
	}
	if err := tied(os.Getpid()); err != nil {
		t.Error("a small one goes:", err)
	}
}

// A container that can write next to a directory that is mounted into it can put a link to something of the host there.
func TestOpenTakesOnlyWhatTheContainerSees(t *testing.T) {
	dir := t.TempDir()
	mounted, file := filepath.Join(dir, "mounted"), filepath.Join(dir, "file")
	if err := os.Mkdir(mounted, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c := container{PID: os.Getpid(), Sources: []string{"/", mounted, file}, Trees: []wire.Tree{{At: "/"}, {At: mounted}, {At: file}}}
	trees, err := c.open()
	if err != nil || len(trees) != 3 {
		t.Fatal(trees, err)
	}
	other := filepath.Join(dir, "other")
	if err := os.Symlink("/etc", other); err != nil {
		t.Fatal(err)
	}
	c.Sources[1] = other // where the path leads now, while the container still sees what was there when it started
	if _, err := c.open(); err == nil {
		t.Fatal("it took what the link leads to")
	}
}

// What docker update has changed since the container started is in no file that the runtime got.
func TestLimitsOfNow(t *testing.T) {
	const file = `{"linux":{"resources":{"memory":{"limit":100,"swap":9223372036854771712},"cpu":{"shares":512,"quota":50000,"period":100000},"pids":{"limit":9},"blockIO":{"throttleReadIOPSDevice":[{"rate":7}]}}},"root":{"path":"r"}}`
	for now, want := range map[string]string{
		`{}`: file,
		`{"Memory":0,"PidsLimit":null,"CpusetCpus":""}`:                                                          file,
		`{"Memory":200,"MemorySwap":-1,"NanoCpus":1500000000,"CpuShares":700,"CpusetCpus":"0-1","PidsLimit":-1}`: `{"linux":{"resources":{"memory":{"limit":200,"swap":-1},"cpu":{"shares":700,"quota":150000,"period":100000,"cpus":"0-1"},"pids":{"limit":-1},"blockIO":{"throttleReadIOPSDevice":[{"rate":7}]}}},"root":{"path":"r"}}`,
		`{"PidsLimit":0}`: `{"linux":{"resources":{"memory":{"limit":100,"swap":9223372036854771712},"cpu":{"shares":512,"quota":50000,"period":100000},"pids":{"limit":-1},"blockIO":{"throttleReadIOPSDevice":[{"rate":7}]}}},"root":{"path":"r"}}`, // docker update --pids-limit -1
		`{"MemoryReservation":50,"CpuQuota":70000,"CpuPeriod":200000,"PidsLimit":11,"BlkioWeight":300}`: `{"linux":{"resources":{"memory":{"limit":100,"swap":9223372036854771712,"reservation":50},"cpu":{"shares":512,"quota":70000,"period":200000},"pids":{"limit":11},"blockIO":{"weight":300,"throttleReadIOPSDevice":[{"rate":7}]}}},"root":{"path":"r"}}`,
	} {
		var i inspected
		if err := json.Unmarshal([]byte(`{"HostConfig":`+now+`}`), &i); err != nil {
			t.Fatal(err)
		}
		got, err := i.HostConfig.limits.into([]byte(file))
		if err != nil {
			t.Fatal(err)
		}
		if tidy(t, string(got)) != tidy(t, want) {
			t.Errorf("%s\ngot  %s\nwant %s", now, got, want)
		}
	}
	if got, err := (limits{Memory: 5}).into([]byte(`{}`)); err != nil || string(got) != `{"linux":{"resources":{"memory":{"limit":5}}}}` {
		t.Errorf("%s %v", got, err)
	}
}

// Volumes are named by where they are, and not by how they were asked for.
func TestPlacesOfMounts(t *testing.T) {
	got, err := inPlace([]byte(`{"mounts":[{"destination":"/var/run/x","type":"bind","source":"/a"},{"destination":"/var/run/x","type":"tmpfs"},{"destination":"/b","type":"bind"}],"n":9223372036854771712}`),
		map[string]string{"/var/run/x": "/run/x", "/b": "/b"})
	if want := `{"mounts":[{"destination":"/run/x","type":"bind","source":"/a"},{"destination":"/var/run/x","type":"tmpfs"},{"destination":"/b","type":"bind"}],"n":9223372036854771712}`; err != nil || tidy(t, string(got)) != tidy(t, want) {
		t.Errorf("%s %v", got, err)
	}
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	dir := t.TempDir()
	odd := filepath.Join(dir, "with a space")
	if err := errors.Join(os.Mkdir(odd, 0o700), os.Symlink("with a space", filepath.Join(dir, "link")), unix.Mount("none", odd, "tmpfs", 0, "")); err != nil {
		t.Skip("cannot mount here: ", err)
	}
	defer unix.Unmount(odd, 0)
	c := &container{PID: os.Getpid()}
	for path, want := range map[string]string{odd: odd, filepath.Join(dir, "link"): odd, "/": "/"} {
		if at, err := c.mountedAt(path); err != nil || at != want {
			t.Errorf("%s is at %q: %v", path, at, err)
		}
	}
	if at, err := c.mountedAt(filepath.Join(dir, "nothing")); err == nil {
		t.Errorf("what is not there is at %q", at)
	}
}

func tidy(t *testing.T, text string) string {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// What did not fit into memory was on the old host's disk. A machine has none for that, so there it gets as much memory as it had of both.
func TestWithoutSwap(t *testing.T) {
	const file = `{"linux":{"resources":{"memory":{"limit":%s,"swap":%s}}}}`
	for _, c := range []struct {
		limit, swap string
		holds       int64
		want        string
	}{
		{"100", "200", 90, "100"}, {"100", "200", 150, "200"}, {"100", "-1", 150, "-1"}, {"100", "100", 150, "100"}, {"100", "0", 150, "100"}, {"-1", "-1", 150, "-1"},
		{"9223372036854771712", "9223372036854771712", 150, "9223372036854771712"},
	} {
		got, err := withoutSwap(fmt.Appendf(nil, file, c.limit, c.swap), c.holds)
		if want := fmt.Sprintf(file, c.want, c.swap); err != nil || string(got) != want {
			t.Errorf("it holds %d: %s, and not %s: %v", c.holds, got, want, err)
		}
	}
	for _, none := range []string{`{}`, `{"linux":{"resources":{}}}`} {
		if got, err := withoutSwap([]byte(none), 150); err != nil || string(got) != none {
			t.Errorf("%s: %v", got, err)
		}
	}
}

// Each process counts with all that it has, also with what the kernel has only once for several.
func TestAnonymous(t *testing.T) {
	me := os.Getpid()
	one, _ := anonymous([]int{me})
	if two, _ := anonymous([]int{me, me}); one < 1<<20 || two < one*3/2 {
		t.Errorf("one process has %d bytes, and two of the same kind %d", one, two)
	}
	if none, _ := anonymous([]int{1 << 30}); none != 0 {
		t.Errorf("one that is not there has %d bytes", none)
	}
}
