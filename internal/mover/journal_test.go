package mover

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// A mover that was killed while it waited for the disk is still there until the disk answers. It is dead all the same, and
// recovery must not take it for a move under way.
func TestKilledButStuck(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	dir := t.TempDir()
	image, at := filepath.Join(dir, "image"), filepath.Join(dir, "at")
	os.Mkdir(at, 0o700)
	if err := exec.Command("sh", "-c", `truncate -s 16M "$0" && mkfs.ext4 -q "$0" && mount -o loop "$0" "$1" && fsfreeze -f "$1"`, image, at).Run(); err != nil {
		exec.Command("umount", at).Run()
		t.Skip("cannot make a file system that stands still:", err)
	}
	stuck := exec.Command("touch", filepath.Join(at, "x"))
	defer func() {
		exec.Command("fsfreeze", "-u", at).Run()
		stuck.Wait()
		exec.Command("umount", at).Run()
	}()
	if err := stuck.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if started(stuck.Process.Pid) == "" {
		t.Fatal("a process that waits for its disk counts as dead")
	}
	stuck.Process.Kill()
	time.Sleep(50 * time.Millisecond)
	if raw, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(stuck.Process.Pid), "stat")); len(raw) == 0 {
		t.Fatal("it ended at once: this test shows nothing")
	}
	if since := started(stuck.Process.Pid); since != "" {
		t.Fatalf("a killed process counts as alive, since %s", since)
	}
}
