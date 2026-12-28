package mover

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	_, group, _ := strings.Cut(strings.TrimSpace(string(raw)), "::")
	c := &container{Cgroup: group}
	known, err := unix.Eventfd(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(known)
	if err := c.tied(); err != nil && strings.Contains(err.Error(), fmt.Sprintf("process %d ", os.Getpid())) { // others are in this group too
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
	if err := c.tied(); err == nil || !strings.Contains(err.Error(), "io_uring") {
		t.Errorf("a program with io_uring: %v", err)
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
