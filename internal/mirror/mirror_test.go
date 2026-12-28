package mirror

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

func send(t *testing.T, s *Sender, dst string, suspect map[Inode]bool) Sent {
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
	send(t, s, dst, map[Inode]bool{is(t, path): true})
	got, _ := os.ReadFile(filepath.Join(dst, "mapped"))
	if got[0] != 1 || got[1] != 2 {
		t.Fatalf("the copy holds %v", got[:2])
	}
}

func is(t *testing.T, path string) Inode {
	t.Helper()
	var st unix.Stat_t
	must(t, unix.Stat(path, &st))
	return Inode{uint64(st.Dev), st.Ino}
}

// The program has mapped a file by its second name. The first one is the one that is looked at.
func TestMappedByItsSecondName(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	first, second := filepath.Join(src, "a"), filepath.Join(src, "b")
	must(t, os.WriteFile(first, make([]byte, 2*block), 0o600))
	must(t, os.Link(first, second))
	f, err := os.OpenFile(second, os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	mem, err := unix.Mmap(int(f.Fd()), 0, 2*block, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(t, err)
	defer unix.Munmap(mem)
	mem[0] = 1
	time.Sleep(aSecond + 4*aTick) // or it is compared for being so new
	s := from(t, src)
	s.Landed = time.Now()
	send(t, s, dst, nil)
	mem[1] = 2
	time.Sleep(4 * aTick)
	s.Still, s.Landed = true, time.Now()
	send(t, s, dst, map[Inode]bool{is(t, second): true})
	same(t, src, dst)
}

// In a file system that lives in memory, a program maps a file for a moment, reads it, writes to it, and is gone before anybody looks.
// No time changes.
func TestMappedForAMomentInMemory(t *testing.T) {
	src, err := os.MkdirTemp("/dev/shm", "transplant")
	must(t, err)
	defer os.RemoveAll(src)
	dst, path := t.TempDir(), filepath.Join(src, "segment")
	must(t, os.WriteFile(path, make([]byte, 2*block), 0o600))
	time.Sleep(aSecond + 4*aTick)
	s := from(t, src)
	s.Landed = time.Now()
	send(t, s, dst, nil)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	must(t, err)
	mem, err := unix.Mmap(int(f.Fd()), 0, 2*block, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(t, err)
	mem[1] = mem[0] + 7
	must(t, unix.Munmap(mem))
	must(t, f.Close())
	s.Still, s.Landed = true, time.Now()
	if sent := send(t, s, dst, nil); sent.Bytes != block {
		t.Errorf("%d bytes were sent for one that was written", sent.Bytes)
	}
	same(t, src, dst)
}

// Something has changed in a file, and nothing that is looked at says so. That should not happen. Who does not want to rely on it has
// all files read again, and is told.
func TestDoubt(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "file")
	must(t, os.WriteFile(path, bytes.Repeat([]byte("old "), block), 0o600))
	must(t, os.WriteFile(filepath.Join(src, "other"), []byte("as it was"), 0o600))
	time.Sleep(aSecond + 4*aTick)
	for _, doubt := range []bool{false, true} {
		dst := t.TempDir()
		s := from(t, src)
		s.Landed = time.Now()
		send(t, s, dst, nil)
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		must(t, err)
		_, err = f.WriteAt(fmt.Appendf(nil, "doubt %v", doubt), 2*block)
		must(t, err)
		must(t, f.Close())
		var st unix.Stat_t
		must(t, unix.Stat(path, &st))
		s.known[0]["file"].ctime = st.Ctim.Nano() // so it seems to have been looked at after that
		s.known[0]["file"].sure = st.Ctim.Nano() + 1
		s.Still, s.Doubt = true, doubt
		sent := send(t, s, dst, nil)
		if now, _ := os.ReadFile(filepath.Join(dst, "file")); bytes.Contains(now, []byte("doubt")) != doubt {
			t.Errorf("with doubt %v, the copy has what was written: %v", doubt, !doubt)
		}
		if doubt != slices.Equal(sent.Missed, []string{path}) || !doubt && sent.Missed != nil {
			t.Errorf("with doubt %v it says that it had missed %q", doubt, sent.Missed)
		}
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

// A program writes to a large file in every way there is, and also cuts it, makes holes in it and puts another in its place,
// while it is copied. Then it stops, and one more pass has to bring over the rest, though that reads only a part of the file.
func TestLargeFilesAreFollowed(t *testing.T) {
	const size = 48 << 20
	src, dst := t.TempDir(), t.TempDir()
	path := filepath.Join(src, "table")
	rng, times := rand.New(rand.NewPCG(rand.Uint64(), 1)), rand.New(rand.NewPCG(rand.Uint64(), 2))
	noise := func(b []byte) []byte {
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		return b
	}
	must(t, os.WriteFile(path, noise(make([]byte, size)), 0o600))
	seen, err := Follow("transplant_test")
	if err != nil {
		t.Skip("no tracing here: ", err)
	}
	defer seen.Close()
	if f, err := os.Open(path); err != nil {
		t.Fatal(err)
	} else if _, ok := followable(int(f.Fd())); !ok {
		t.Skip("this is not ext4")
	}
	direct, err := unix.Mmap(-1, 0, 64<<10, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	must(t, err)
	s := from(t, src)
	s.Seen = seen
	send(t, s, dst, nil)
	read := int64(0)
	for round := range 60 {
		plain, stop, stopped := round%2 == 0, make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			must(t, err)
			must(t, f.Truncate(size)) // the round before may have cut something out
			defer func() { f.Close() }()
			past, err := os.OpenFile(path, os.O_RDWR|unix.O_DIRECT, 0)
			must(t, err)
			defer func() { past.Close() }()
			mem, err := unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
			must(t, err)
			defer unix.Munmap(mem)
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				at := rng.Int64N(size - 1<<20)
				switch kind := rng.IntN(100); {
				case kind < 40:
					_, err = f.WriteAt(noise(make([]byte, 1+rng.IntN(20000))), at)
				case kind < 60:
					if plain { // or its end may be before this, and to touch what is behind that is an error
						mem[at]++
					}
				case kind < 80:
					n := (1 + rng.IntN(15)) << 12
					noise(direct[:n])
					_, err = past.WriteAt(direct[:n], at&^4095)
				case kind < 90:
					time.Sleep(time.Millisecond)
				case plain:
				case kind < 92:
					err = unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, at, 1+rng.Int64N(300<<10))
				case kind < 94:
					err = unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_ZERO_RANGE, at, 1+rng.Int64N(300<<10))
				case kind < 95:
					err = unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_COLLAPSE_RANGE, 1<<20, 1<<20)
				case kind < 96:
					err = unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_INSERT_RANGE, 1<<20, 1<<20)
				case kind < 97:
					if err = f.Truncate(at); err == nil {
						err = f.Truncate(size)
					}
				case kind < 98: // another file, with the same name and size, and perhaps the same number
					f.Close()
					past.Close()
					must(t, os.Remove(path))
					f, err = os.Create(path)
					must(t, err)
					must(t, f.Truncate(size))
					past, err = os.OpenFile(path, os.O_RDWR|unix.O_DIRECT, 0)
				}
				if err != nil && err != unix.EINVAL { // to cut out what is behind the end
					t.Error(err)
					return
				}
			}
		}()
		for range 1 + times.IntN(3) {
			time.Sleep(time.Duration(times.IntN(30)) * time.Millisecond)
			send(t, s, dst, nil)
		}
		close(stop)
		<-stopped
		s.Still = true
		last := send(t, s, dst, nil)
		s.Still = false
		if same(t, src, dst); plain {
			read += last.Read
		}
		send(t, s, dst, nil)
	}
	t.Logf("the last passes read %d KiB of %d on average", read/30>>10, size>>10)
	if read/30 > size*9/10 { // how much was written meanwhile depends on the computer
		t.Fatal("they read all of it")
	}
}

// Two disks can each have a file with the same number, and a directory can be in the container twice. What is written to one of them has
// to reach every copy that it belongs to, though the kernel only tells the number.
func TestSameNumberTwice(t *testing.T) {
	src, one, two := t.TempDir(), t.TempDir(), t.TempDir()
	path := filepath.Join(src, "table")
	must(t, os.WriteFile(path, bytes.Repeat([]byte("old page"), 40<<20/8), 0o600))
	seen, err := Follow("transplant_test")
	if err != nil {
		if os.Getenv("GITHUB_ACTIONS") != "" && os.Getuid() == 0 {
			t.Fatal(err)
		}
		t.Skip("no tracing here: ", err)
	}
	defer seen.Close()
	first, err := Open(src)
	must(t, err)
	second, err := Open(src)
	must(t, err)
	s := NewSender(first, second)
	s.Seen = seen
	pass := func() (sent Sent) {
		t.Helper()
		var wire bytes.Buffer
		sent, err := s.Pass(&wire, nil)
		must(t, err)
		must(t, Receive(&wire, []string{one, two}))
		return sent
	}
	pass()
	for i := range 3 {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		must(t, err)
		_, err = f.WriteAt(fmt.Appendf(nil, "new page %d", i), int64(3+i)*block)
		must(t, err)
		must(t, f.Close())
		s.Still = i == 2
		sent := pass()
		same(t, src, one)
		same(t, src, two)
		// The kernel tells of a write by the piece that it keeps in memory, which can be 2 MiB large.
		if ok := s.known[0]["table"].followed; ok && sent.Read > 2*(4<<20) {
			t.Errorf("it read %d bytes again", sent.Read)
		}
	}
}

func TestTheSameNumberOnTwoDisks(t *testing.T) {
	here, there := owner{0, Inode{1, 77}}, owner{1, Inode{2, 77}}
	f := &Follower{files: map[uint64]map[owner]*written{77: {here: {blocks: map[int64]bool{}}, there: {blocks: map[int64]bool{}}}}, err: nil}
	must(t, f.note("py-1 [002] d..1. 971.0: writeback_dirty_folio: bdi 253:0: ino=77 index=17"))
	for _, o := range []owner{here, there} { // the first that takes them leaves the other its own
		if !f.touched(o) || !f.files[77][o].blocks[4] {
			t.Errorf("%v has not heard of it", o)
		}
		f.files[77][o] = &written{blocks: map[int64]bool{}}
	}
}

// A file grows just after the pass has looked at it. What is new has to be written to the disk as well, or nobody hears of it
// when it is written once more.
func TestGrownSinceItWasLookedAt(t *testing.T) {
	const size = 40 << 20 // where a step of clean ends, or that step covers what is new all the same
	src := t.TempDir()
	path := filepath.Join(src, "table")
	must(t, os.WriteFile(path, bytes.Repeat([]byte{1}, size), 0o600))
	seen, err := Follow("transplant_test")
	if err != nil {
		t.Skip("no tracing here: ", err)
	}
	defer seen.Close()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	if _, ok := followable(int(f.Fd())); !ok {
		t.Skip("this is not ext4")
	}
	s := from(t, src)
	s.Seen = seen
	var looked unix.Stat_t
	must(t, unix.Fstat(int(f.Fd()), &looked))
	of := owner{0, Inode{uint64(looked.Dev), looked.Ino}}
	must(t, seen.add(of))
	grow := func() {
		_, err := f.WriteAt(bytes.Repeat([]byte{2}, block), size)
		must(t, err)
	}
	grow()
	now := &known{Inode: of.Inode}
	(&pass{Sender: s}).follow(f, &looked, now)
	if !now.followed {
		t.Fatal("it is not followed")
	}
	grow()
	if blocks, ok := seen.take(of); !ok || !blocks[size/block] {
		t.Fatalf("written to again, but it hears only of %v, %v", blocks, ok)
	}
}

// Of some changes the kernel tells when they begin, and not when they are done. So they count for the next pass too.
func TestChangesThatOnlyBegin(t *testing.T) {
	for line, want := range map[string]bool{
		"py-1 [001] ..... 971.0: ext4_punch_hole: dev 253,1 ino 77 offset 65536 len 2 mode KEEP_SIZE|PUNCH_HOLE": true,
		"py-1 [001] ..... 971.0: ext4_collapse_range: dev 253,1 ino 77 offset 1048576 len 1048576":               true,
		"py-1 [001] ..... 971.0: ext4_truncate_enter: dev 253,1 ino 77 blocks 98304":                             false,
		"py-1 [002] d..1. 971.0: writeback_dirty_folio: bdi 253:0: ino=77 index=17":                              false,
	} {
		w := &written{blocks: map[int64]bool{}}
		must(t, (&Follower{files: map[uint64]map[owner]*written{77: {owner{}: w}}}).note(line))
		if got := w.again != nil && w.again.all == w.all && w.again.blocks[1] == w.blocks[1]; got != want {
			t.Errorf("%s\n\tcounts for the next pass too: %v", line, got)
		}
	}
}

// What the kernel's lines mean: which blocks of a file have to be read again. The numbers are those of a block, 16 KiB.
func TestNote(t *testing.T) {
	for line, want := range map[string]string{
		"py-1 [002] d..1. 971.017975: writeback_dirty_folio: bdi 253:0: ino=77 index=17":                                                         "4",
		"py-1 [002] d..1. 971.017975: writeback_dirty_folio: bdi 253:0: ino=77 index=48":                                                         "12 13 14 15",
		"py-1 [002] d..1. 971.017975: writeback_dirty_folio: bdi 253:0: ino=77 index=64":                                                         "16 17 18 19 20 21 22 23 24 25 26 27 28 29 30 31",
		"py-1 [002] d..1. 971.017975: writeback_dirty_folio: bdi 253:0: ino=78 index=64":                                                         "",
		"py-1 [001] ..... 971.0: iomap_dio_rw_begin: dev 253:1 ino 0x4d size 0x100000 offset 0x20000 length 0x2000 done_before 0x0 flags DIRECT": "8",
		"py-1 [001] ..... 971.0: iomap_dio_complete: dev 253:1 ino 0x4d size 0x100000 offset 0x32000 flags DIRECT aio 0 error 0 ret 8192":        "12",
		"py-1 [001] ..... 971.0: iomap_dio_complete: dev 253:1 ino 0x4d size 0x100000 offset 0x32000 flags DIRECT aio 0 error -5 ret -5":         "all",
		"py-1 [001] ..... 971.0: ext4_punch_hole: dev 253,1 ino 77 offset 65535 len 2 mode KEEP_SIZE|PUNCH_HOLE":                                 "3 4",
		"py-1 [001] ..... 971.0: ext4_collapse_range: dev 253,1 ino 77 offset 1048576 len 1048576":                                               "all",
		"py-1 [001] ..... 971.0: ext4_truncate_enter: dev 253,1 ino 77 blocks 98304":                                                             "all",
		"a: writeback_dirty_folio: ino=1 [002] d..1. 971.0: writeback_dirty_folio: bdi 253:0: ino=77 index=1":                                    "0",
		"py-1 [001] ..... 971.0: ext4_something_new: dev 253,1 ino 77":                                                                           "error",
		"CPU:3 [LOST 12 EVENTS]": "error",
	} {
		w := &written{blocks: map[int64]bool{}}
		f := &Follower{files: map[uint64]map[owner]*written{77: {owner{}: w}}}
		err := f.note(line)
		var got []string
		for _, b := range slices.Sorted(maps.Keys(w.blocks)) {
			got = append(got, fmt.Sprint(b))
		}
		if w.all {
			got = []string{"all"}
		}
		if err != nil {
			got = []string{"error"}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s\n\tmeans %v, and not %s", line, got, want)
		}
	}
}

// A write changes the time of a file when it begins, and its content when the disk gets to it. Here that takes more than a second. A
// second store through a mapping stands for the late one, because it changes no time either.
func TestAWriteThatLandsLate(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	path := filepath.Join(src, "f")
	must(t, os.WriteFile(path, make([]byte, 3*block), 0o600))
	must(t, os.WriteFile(filepath.Join(src, "g"), make([]byte, 3*block), 0o600))
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	mem, err := unix.Mmap(int(f.Fd()), 0, 3*block, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(t, err)
	defer unix.Munmap(mem)
	mem[block] = 1
	time.Sleep(1500 * time.Millisecond)
	s := from(t, src)
	send(t, s, dst, nil)
	mem[block+1] = 2
	s.Still = true
	send(t, s, dst, nil)
	same(t, src, dst)

	// Once it is known that all writes until now have landed, only what has changed since is compared again. If the kernel has written
	// the page to the disk in between, the second store did change the time, and that has to be a moment ago as well.
	time.Sleep(aSecond + 2*aTick)
	s.Landed = time.Now()
	if sent := send(t, s, dst, nil); sent.Read != 6*block {
		t.Errorf("read %d bytes", sent.Read)
	}
	if sent := send(t, s, dst, nil); sent.Read != 0 {
		t.Errorf("read %d bytes of files that have not changed since", sent.Read)
	}
	must(t, os.WriteFile(path, []byte("new"), 0o600))
	send(t, s, dst, nil)
	if sent := send(t, s, dst, nil); sent.Read != 3 {
		t.Errorf("read %d bytes, and the last write may not have landed", sent.Read)
	}
	same(t, src, dst)
}

// A program maps a file for less than a second, and writes to one page twice. The second time changes no time stamp. Nobody has seen the
// mapping, because it is not looked for that often. So the file has to be compared again, also when all writes are known to have landed.
func TestAShortMapping(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	path := filepath.Join(src, "f")
	must(t, os.WriteFile(path, make([]byte, 2*block), 0o600))
	time.Sleep(aSecond + aTick)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	mem, err := unix.Mmap(int(f.Fd()), 0, 2*block, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(t, err)
	mem[1] = 1
	time.Sleep(4 * aTick)
	s := from(t, src)
	s.Landed = time.Now()
	send(t, s, dst, nil)
	mem[2] = 2
	must(t, unix.Munmap(mem))
	s.Still, s.Landed = true, time.Now()
	send(t, s, dst, nil)
	same(t, src, dst)
}

// Directories come and go while they are read, as those do in which a compiler works. That is no reason to give up.
func TestDirectoriesThatVanish(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	stop, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				d := filepath.Join(src, fmt.Sprint(i%4))
				os.MkdirAll(filepath.Join(d, "a", "b"), 0o755)
				os.WriteFile(filepath.Join(d, "a", "b", "c"), []byte("d"), 0o644)
				os.RemoveAll(filepath.Join(src, fmt.Sprint((i+2)%4)))
			}
		}
	}()
	s := from(t, src)
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		send(t, s, dst, nil)
	}
	close(stop)
	<-ended
	s.Still = true
	send(t, s, dst, nil)
	same(t, src, dst)
}

// More names of attributes than fit into 4096 bytes. ext4 cannot hold that many, but memory can.
func TestManyAttributes(t *testing.T) {
	both, err := os.MkdirTemp("/dev/shm", "")
	must(t, err)
	defer os.RemoveAll(both)
	src, dst := filepath.Join(both, "src"), filepath.Join(both, "dst")
	path, n := filepath.Join(src, "f"), 0
	must(t, errors.Join(os.Mkdir(src, 0o755), os.Mkdir(dst, 0o755), os.WriteFile(path, nil, 0o644)))
	for n < 40 && unix.Setxattr(path, fmt.Sprintf("user.%d.%s", n, strings.Repeat("n", 200)), nil, 0) == nil {
		n++
	}
	if n < 40 {
		t.Skipf("no room for more than %d here", n)
	}
	send(t, from(t, src), dst, nil)
	if got := len(xattrs(filepath.Join(dst, "f"))); got != n {
		t.Errorf("%d attributes there, %d in the copy", n, got)
	}
}
