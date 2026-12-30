package mover

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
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

// A container whose memory does not fit under its limit without swap would be ended by the kernel while CRIU copies it.
func TestFits(t *testing.T) {
	defer func(was string) { cgroups = was }(cgroups)
	cgroups = t.TempDir()
	c := &container{Name: "tight", Cgroup: "/some.slice/one.scope"}
	set := func(at string, files map[string]string) {
		os.MkdirAll(filepath.Join(cgroups, at), 0o755)
		for name, text := range files {
			if err := os.WriteFile(filepath.Join(cgroups, at, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	const mib = 1 << 20
	set(c.Cgroup, map[string]string{"cgroup.procs": "1\n", "memory.max": "max\n", "memory.swap.max": "max\n", "memory.swap.current": "0\n", "memory.stat": ""})
	for _, x := range []struct {
		most, above            string
		anon, file, swap, both int64
		good                   bool
	}{
		{"max", "max", 5000, 0, 100, 0, true},
		{"100", "max", 80, 20, 0, 0, true},
		{"100", "max", 98, 1, 0, 0, true},   // there is nothing that has to come back
		{"100", "max", 80, 0, 10, 0, true},  // it can come back
		{"100", "max", 80, 0, 30, 0, false}, // it cannot
		{"100", "max", 80, 0, 30, 25, true}, // most of it is in memory too
		{"max", "100", 80, 0, 30, 0, false}, // the group above has the limit
		{"200", "100", 60, 0, 10, 0, true},
	} {
		bytes := func(s string) string {
			if n, err := strconv.Atoi(s); err == nil {
				return strconv.Itoa(n * mib)
			}
			return s
		}
		files := map[string]string{"memory.max": bytes(x.most), "memory.swap.current": strconv.FormatInt(x.swap*mib, 10),
			"memory.stat": fmt.Sprintf("anon %d\nfile %d\nkernel %d\nshmem 0\nswapcached %d\nslab_reclaimable %d\n", x.anon*mib, x.file*mib, 3*mib, x.both*mib, 2*mib)}
		set(c.Cgroup, files)
		files["memory.max"] = bytes(x.above)
		set("some.slice", files)
		if err := c.fits(); (err == nil) != x.good {
			t.Errorf("%+v: %v", x, err)
		} else if err != nil {
			t.Log(err)
		}
	}
	// What its neighbours have in swap stays there, however much it is. What they have in memory counts for the limit that they share.
	for _, x := range []struct {
		swap, limit, theirs int64
		good                bool
	}{{0, 0, 10, true}, {10, 0, 10, true}, {10, 100, 70, true}, {10, 100, 95, false}, {0, 100, 95, true}} {
		stat := "anon %d\nkernel 0\nshmem 0\nswapcached 0\nslab_reclaimable 0\n"
		set(c.Cgroup, map[string]string{"memory.max": "max", "memory.swap.current": strconv.FormatInt(x.swap*mib, 10), "memory.stat": fmt.Sprintf(stat, 5*mib)})
		set("some.slice", map[string]string{"memory.max": strconv.FormatInt(x.limit*mib, 10), "memory.swap.current": strconv.FormatInt(1<<50, 10), "memory.stat": fmt.Sprintf(stat, x.theirs*mib)})
		if err := c.fits(); (err == nil) != x.good {
			t.Errorf("with neighbours, %+v: %v", x, err)
		}
	}
}

// What processes have in common here, each has for itself in the machine. That must not be more than it may have there.
func TestRoomier(t *testing.T) {
	const file = `{"linux":{"resources":{"memory":{"limit":%d,"swap":%d}}}}`
	const mib = 1 << 20
	for _, c := range []struct{ most, both, holds, more, want, swap int64 }{
		{200, 400, 100, 50, 200, 400}, // there is room
		{200, 400, 260, 90, 295, 400},
		{200, 200, 260, 90, 295, 295},
		{200, -1, 260, 90, 295, -1},
		{200, 0, 199, 0, 205, 0},
		{-1, -1, 260, 90, -1, -1},
	} {
		in := func(n int64) int64 {
			if n > 0 {
				return n * mib
			}
			return n
		}
		got, err := roomier(fmt.Appendf(nil, file, in(c.most), in(c.both)), c.holds*mib, c.more*mib, mib)
		if want := fmt.Sprintf(file, in(c.want), in(c.swap)); err != nil || string(got) != want {
			t.Errorf("%+v\ngot  %s\nwant %s\n%v", c, got, want, err)
		}
	}
	for _, none := range []string{`{}`, `{"linux":{"resources":{}}}`} {
		if got, err := roomier([]byte(none), 150, 50, 1); err != nil || string(got) != none {
			t.Errorf("%s: %v", got, err)
		}
	}
}

// What CRIU took in the machine while it made the processes of Postgres with 60 to 290 clients, and of a shell with 300 to 1200 sleeps.
func TestMaking(t *testing.T) {
	for _, c := range []struct{ processes, mappings, took int }{
		{69, 10021, 86}, {129, 18700, 192}, {259, 37900, 655}, {299, 43768, 879}, {301, 5420, 452}, {601, 10820, 1597}, {1201, 21620, 6138},
	} {
		if got := int(toMake(c.processes, c.mappings) >> 20); got < c.took*6/5 || got > c.took*8/5 {
			t.Errorf("%d processes: %d MiB, and it took %d", c.processes, got, c.took)
		}
	}
	if n := mappings([]int{os.Getpid(), os.Getpid()}); n < 20 {
		t.Errorf("this program has %d mappings, counted twice", n)
	}
}

// A 32-bit program is known by its file.
func TestOf32Bits(t *testing.T) {
	if err := tied(os.Getpid()); err != nil {
		t.Error(err)
	}
	// The smallest one that there can be: it waits in pause().
	small := []byte("\x7fELF\x01\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x03\x00\x01\x00\x00\x00\x54\x80\x04\x08\x34\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x34\x00\x20\x00\x01\x00\x00\x00\x00\x00\x00\x00" +
		"\x01\x00\x00\x00\x00\x00\x00\x00\x00\x80\x04\x08\x00\x80\x04\x08\x60\x00\x00\x00\x60\x00\x00\x00\x05\x00\x00\x00\x00\x10\x00\x00" + "\xb8\x1d\x00\x00\x00\xcd\x80\xeb\xf7\x00\x00\x00")
	path := filepath.Join(t.TempDir(), "small")
	if err := os.WriteFile(path, small, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path)
	if err := cmd.Start(); err != nil {
		t.Skip("this kernel does not run them: ", err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	if err := tied(cmd.Process.Pid); err == nil || !strings.Contains(err.Error(), "32-bit") {
		t.Error("it is not known: ", err)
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
