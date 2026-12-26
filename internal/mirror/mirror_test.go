package mirror

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func from(t *testing.T, path string) *Sender {
	t.Helper()
	tree, err := Open(path)
	must(t, err)
	t.Cleanup(func() { tree.Root.Close() })
	return NewSender(tree)
}

func send(t *testing.T, s *Sender, dst string, suspect map[Place]bool) Sent {
	t.Helper()
	var wire bytes.Buffer
	sent, err := s.Pass(&wire, suspect)
	must(t, err)
	must(t, Receive(&wire, []string{dst}))
	return sent
}

// listing describes a tree: kind, mode, owner, size, link, time, content.
func listing(t *testing.T, root string) string {
	t.Helper()
	out, err := exec.Command("sh", "-c", `[ -d "$1" ] || exec cat "$1"; cd "$1" && find . ! -type s | sort | while read -r f; do stat -c '%N %f %u %g %h %Y' "$f"; [ -f "$f" ] && [ ! -L "$f" ] && sha256sum "$f"; done; true`, "sh", root).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	return string(out)
}

func same(t *testing.T, src, dst string) {
	t.Helper()
	if a, b := listing(t, src), listing(t, dst); a != b {
		in := func(line, all string) bool { return strings.Contains("\n"+all, "\n"+line+"\n") }
		for _, line := range strings.Split(a, "\n") {
			if !in(line, b) {
				t.Errorf("only in the source: %s", line)
			}
		}
		for _, line := range strings.Split(b, "\n") {
			if !in(line, a) {
				t.Errorf("only in the copy:   %s", line)
			}
		}
		t.FailNow()
	}
}

func TestPassesFollowRandomChanges(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	rng := rand.New(rand.NewPCG(1, 2))
	s := from(t, src)
	name := func() string {
		return filepath.Join(src, fmt.Sprintf("d%d", rng.IntN(4)), fmt.Sprintf("f%d", rng.IntN(12)))
	}
	for round := range 40 {
		for range 25 {
			path := name()
			os.MkdirAll(filepath.Dir(path), 0o755)
			switch rng.IntN(9) {
			case 0, 1:
				os.RemoveAll(path)
				data := make([]byte, rng.IntN(400<<10))
				for i := range data {
					data[i] = byte(rng.Uint32())
				}
				must(t, os.WriteFile(path, data, 0o644))
			case 2, 3:
				if f, err := os.OpenFile(path, os.O_RDWR, 0); err == nil {
					st, _ := f.Stat()
					f.WriteAt([]byte("changed"), rng.Int64N(st.Size()+1))
					f.Close()
				}
			case 4:
				os.Truncate(path, rng.Int64N(300<<10))
			case 5:
				os.RemoveAll(path)
			case 6:
				os.RemoveAll(path)
				os.Symlink(fmt.Sprintf("../d%d", rng.IntN(4)), path)
			case 7:
				other := name()
				if st, err := os.Lstat(other); err == nil && st.Mode().IsRegular() && other != path {
					os.RemoveAll(path)
					os.Link(other, path)
				}
			case 8:
				os.RemoveAll(path)
				os.MkdirAll(filepath.Join(path, "below"), 0o700)
			}
		}
		send(t, s, dst, nil)
		if round%5 == 4 {
			same(t, src, dst)
		}
	}
}

func TestSpecialFilesAndAttributes(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	must(t, os.WriteFile(filepath.Join(src, "suid"), []byte("x"), 0o644))
	must(t, os.Chown(filepath.Join(src, "suid"), 70, 70))
	must(t, os.Chmod(filepath.Join(src, "suid"), 0o755|os.ModeSetuid))
	must(t, unix.Mkfifo(filepath.Join(src, "pipe"), 0o600))
	must(t, os.WriteFile(filepath.Join(src, "sparse"), []byte("start"), 0o600))
	must(t, os.Truncate(filepath.Join(src, "sparse"), 200<<20))
	send(t, from(t, src), dst, nil)
	same(t, src, dst)
	var st unix.Stat_t
	must(t, unix.Stat(filepath.Join(dst, "sparse"), &st))
	if st.Blocks*512 > 1<<20 {
		t.Fatalf("the hole of 200 MiB takes %d bytes in the copy", st.Blocks*512)
	}
}

func TestOnlyChangedBlocksTravel(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	path := filepath.Join(src, "big")
	must(t, os.WriteFile(path, bytes.Repeat([]byte("0123456789abcdef"), 2<<20), 0o600))
	s := from(t, src)
	first := send(t, s, dst, nil)
	f, _ := os.OpenFile(path, os.O_RDWR, 0)
	f.WriteAt([]byte("new"), 20<<20)
	f.Close()
	second := send(t, s, dst, nil)
	if first.Bytes != 32<<20 || second.Bytes != block {
		t.Fatalf("sent %d, then %d", first.Bytes, second.Bytes)
	}
	same(t, src, dst)
}

// A store through a shared mapping whose page is already dirty changes no time stamp. Only a suspect is caught.
func TestWritesThroughAMapping(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	path := filepath.Join(src, "mapped")
	must(t, os.WriteFile(path, make([]byte, 3*block), 0o600))
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	mem, err := unix.Mmap(int(f.Fd()), 0, 3*block, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(t, err)
	defer unix.Munmap(mem)
	mem[0] = 1
	s := from(t, src)
	send(t, s, dst, nil)
	mem[1] = 2
	send(t, s, dst, map[Place]bool{{0, "mapped"}: true})
	got, _ := os.ReadFile(filepath.Join(dst, "mapped"))
	if got[0] != 1 || got[1] != 2 {
		t.Fatalf("the copy holds %v", got[:2])
	}
}

func TestPathsOutsideAreRefused(t *testing.T) {
	for _, bad := range []string{"../x", "/etc/x", "a/../../x"} {
		s, dst := from(t, t.TempDir()), t.TempDir()
		var wire bytes.Buffer
		_, err := s.Pass(&wire, nil)
		must(t, err)
		wire.Reset()
		enc := gob.NewEncoder(&wire)
		must(t, enc.Encode(entry{Op: opFile, Path: bad}))
		if err := Receive(&wire, []string{dst}); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("%s: %v", bad, err)
		}
	}
}

// Content of a file with several names is remembered under one of them only. The other must not be taken for known.
func TestZerosOverAFormerLink(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	s := from(t, src)
	full := bytes.Repeat([]byte("x"), 3*block)
	must(t, os.WriteFile(filepath.Join(src, "a"), full, 0o644))
	must(t, os.Link(filepath.Join(src, "a"), filepath.Join(src, "b")))
	send(t, s, dst, nil)
	must(t, os.Remove(filepath.Join(src, "a")))
	must(t, os.Truncate(filepath.Join(src, "b"), 0))
	must(t, os.Truncate(filepath.Join(src, "b"), 3*block))
	send(t, s, dst, nil)
	same(t, src, dst)
}

func TestAttributesThatWentAway(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	s, at := from(t, src), filepath.Join(src, "f")
	must(t, os.WriteFile(at, []byte("x"), 0o644))
	if err := unix.Setxattr(at, "user.one", []byte("1"), 0); err != nil {
		t.Skip("no attributes here: ", err)
	}
	send(t, s, dst, nil)
	must(t, unix.Removexattr(at, "user.one"))
	send(t, s, dst, nil)
	if left := xattrs(filepath.Join(dst, "f")); len(left) != 0 {
		t.Fatalf("still there: %v", left)
	}
}

// The programs in the container run while their files are copied, and are root there. Here one swaps a file, and a directory,
// for a link that leads out of the tree, all the time. The copy may hold the link, but never what is behind it.
func TestLinksOutOfTheTree(t *testing.T) {
	host, src := t.TempDir(), t.TempDir()
	secret := []byte("only for root on the host")
	must(t, os.WriteFile(filepath.Join(host, "key"), secret, 0o600))
	in := func(name string) string { return filepath.Join(src, name) }
	must(t, os.WriteFile(in("file"), []byte("mine"), 0o644))
	must(t, os.Symlink(filepath.Join(host, "key"), in("link")))
	must(t, os.Mkdir(in("dir"), 0o755))
	must(t, os.Symlink(host, in("dirlink")))
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				unix.Renameat2(unix.AT_FDCWD, in("file"), unix.AT_FDCWD, in("link"), unix.RENAME_EXCHANGE)
				unix.Renameat2(unix.AT_FDCWD, in("dir"), unix.AT_FDCWD, in("dirlink"), unix.RENAME_EXCHANGE)
			}
		}
	}()
	for range 1500 {
		var wire bytes.Buffer
		_, err := from(t, src).Pass(&wire, nil)
		must(t, err)
		if bytes.Contains(wire.Bytes(), secret) {
			t.Error("a file of the host was sent")
			break
		}
	}
	close(stop)
	<-stopped
	s, dst := from(t, src), t.TempDir()
	send(t, s, dst, nil)
	same(t, src, dst)
}

// A program that writes a file anew empties it first. What the sender sees just then must not outlive the next pass.
func TestFilesWrittenAnew(t *testing.T) {
	data := make([]byte, 3*block+100)
	for i := range data {
		data[i] = byte(rand.Uint32())
	}
	src, dst := t.TempDir(), t.TempDir()
	path := filepath.Join(src, "state")
	s := from(t, src)
	for round := range 500 {
		must(t, os.WriteFile(path, data, 0o644))
		send(t, s, dst, nil)
		wrote := make(chan struct{})
		go func() {
			defer close(wrote)
			for n := range 4 {
				data[0] = byte(n)
				os.WriteFile(path, data, 0o644)
			}
		}()
		send(t, s, dst, nil)
		<-wrote
		send(t, s, dst, nil)
		if got, _ := os.ReadFile(filepath.Join(dst, "state")); !bytes.Equal(got, data) {
			t.Fatalf("round %d: the copy is not the file", round)
		}
	}
}

// A single file can be a tree, as a bind mount of one is, and the way to it a link.
func TestATreeOfOneFile(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	must(t, os.WriteFile(filepath.Join(src, "zone"), []byte("UTC"), 0o644))
	must(t, os.Symlink("zone", filepath.Join(src, "localtime")))
	s := from(t, filepath.Join(src, "localtime"))
	send(t, s, filepath.Join(dst, "f"), nil)
	same(t, filepath.Join(src, "zone"), filepath.Join(dst, "f"))
	must(t, os.WriteFile(filepath.Join(src, "zone"), []byte("CET"), 0o644))
	send(t, s, filepath.Join(dst, "f"), nil)
	same(t, filepath.Join(src, "zone"), filepath.Join(dst, "f"))
}
