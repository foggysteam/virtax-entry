package mover

import (
	"os"
	"path/filepath"
	"testing"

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
