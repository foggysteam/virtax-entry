package mover

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"transplant/internal/wire"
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
	if Started(stuck.Process.Pid) == "" {
		t.Fatal("a process that waits for its disk counts as dead")
	}
	stuck.Process.Kill()
	time.Sleep(50 * time.Millisecond)
	if raw, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(stuck.Process.Pid), "stat")); len(raw) == 0 {
		t.Fatal("it ended at once: this test shows nothing")
	}
	if since := Started(stuck.Process.Pid); since != "" {
		t.Fatalf("a killed process counts as alive, since %s", since)
	}
}

// This host lost its power after the gate was opened, or its firewall was loaded anew. Then only the copy can say who has the
// connection. It speaks only after it was released, so if it was not, the original goes on and nothing is lost.
func TestOwnerWhenTheGateIsGone(t *testing.T) {
	if _, err := exec.LookPath("nft"); err != nil || os.Getuid() != 0 {
		t.Skip("needs nft and root")
	}
	const token, mark = "0123456789abcdef0123456789abcdef", "themark"
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var says wire.Status
	go func() {
		for {
			raw, err := l.Accept()
			if err != nil {
				return
			}
			conn, err := wire.Accept(raw.(*net.TCPConn), token)
			if err != nil {
				continue
			}
			var q wire.Request
			wire.Read(conn, &q)
			result, _ := json.Marshal(says)
			wire.Write(conn, wire.Reply{Result: result})
			conn.Close()
		}
	}()
	j := &journal{Container: container{ID: "0123456789abcdef"}, Machine: machine{Agent: l.Addr().String(), Token: token, Mark: mark}}
	for _, x := range []struct {
		step string
		says wire.Status
		want owner
	}{
		{"copy", wire.Status{}, original},
		{"commit", wire.Status{Move: mark, Running: true}, original},
		{"commit", wire.Status{Move: mark, Running: true, Released: true}, moved},
		{"commit", wire.Status{Move: "another", Running: true, Released: true}, original},
		{"release", wire.Status{}, moved},
	} {
		j.Step, says = x.step, x.says
		if who, err := j.owner(context.Background()); err != nil || who != x.want {
			t.Errorf("%s, %+v: %s, %v", x.step, x.says, who, err)
		}
	}
	l.Close()
	j.Step = "commit"
	if who, err := j.owner(context.Background()); err == nil {
		t.Errorf("nobody could say it, and still: %s", who)
	}
}

// The process that did a move can be killed when all is done. Whoever watched over it must not say that the move failed, nor take an
// earlier move for it that had the same number.
func TestMovedBeforeItsEnd(t *testing.T) {
	keepsJournalsIn(t)
	j := journal{Container: container{ID: strings.Repeat("d", 64)}, Mover: 4711, Since: "88", Step: "release"}
	if err := os.Mkdir(j.Container.dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		step, since string
		moved       bool
	}{{"release", "88", false}, {"done", "88", true}, {"done", "99", false}} {
		j.Step = x.step
		if err := j.write(); err != nil {
			t.Fatal(err)
		}
		if got := Moved(4711, x.since); got != x.moved {
			t.Errorf("%+v: %v", x, got)
		}
	}
}
