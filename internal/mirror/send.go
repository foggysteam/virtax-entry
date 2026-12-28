package mirror

import (
	"bufio"
	"encoding/gob"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// A write changes the file's times when it begins, and its content some time later: on a slow disk, seconds later. So a file that
// changed this shortly before it was looked at is compared again in the next pass, whatever its times say.
//
// If it is known until when all writes have landed, that is not needed for older ones. But a file written twice within one tick of
// the kernel's clock keeps one change time. And whoever looks for files that are written through a mapping relies on it that one which
// is there for less than a second cannot hide anything, see mover.sendFiles.
const (
	tooRecent = 30 * time.Second
	aSecond   = time.Second
	aTick     = 50 * time.Millisecond
)

type known struct {
	Inode
	size       int64
	mode       uint32
	ctime      int64
	sure       int64 // what was written to it before that was in it when it was looked at
	sums       []uint64
	pass       int
	linkedWith string
	followed   bool
	born       int64
}

type Inode struct{ Dev, Ino uint64 }

// Tree is a directory or a single file, held open. The programs whose files are copied run meanwhile, and may be hostile: they
// can put a link where a directory was a moment ago. So nothing below a tree is ever reached by its path, which could lead
// out of the tree and into the files of this host, but only from one open directory to what is in it.
type Tree struct {
	Name string // for messages
	Root *os.File
}

// Open takes a path that no such program can change.
func Open(path string) (Tree, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return Tree{}, fmt.Errorf("%s: %w", path, err)
	}
	return Tree{path, os.NewFile(uintptr(fd), path)}, nil
}

// Sender remembers what the other side has.
type Sender struct {
	Trees []Tree
	Pace  func(bytes int) // called after so much was read. It returns when the copy may go on
	Seen  *Follower       // knows what is written to large files. Without it they are read as a whole
	Still bool            // nobody writes any more
	Doubt bool            // then read every file once more, also what is known not to have changed

	// All writes that had begun before that had ended by then, if that is known. Then a pass has less to compare again.
	Landed time.Time

	known []map[string]*known
	seed  maphash.Seed
	pass  int
	quiet map[uint64]bool // see keepsQuiet
}

func NewSender(trees ...Tree) *Sender {
	s := &Sender{Trees: trees, seed: maphash.MakeSeed(), quiet: map[uint64]bool{}}
	for range trees {
		s.known = append(s.known, map[string]*known{})
	}
	return s
}

// Sent is what one pass cost.
type Sent struct {
	Files int
	Bytes int64
	Read  int64 // to find what has changed
	Whole int64 // in large files that will have to be read as a whole each time

	Missed []string // files of which something had changed that nobody knew of. Only with Doubt, and none is expected
}

type pass struct {
	*Sender
	out     *gob.Encoder
	tree    int
	links   map[Inode]string
	resent  map[string]bool // files sent again in this pass: what was linked to them has to be linked again
	suspect map[Inode]bool
	sent    Sent
	buf     []byte
}

// Pass sends what changed since the last one. Files in suspect are compared block by block even when their times did not
// change: that is how a file is caught that a program writes through a shared mapping.
func (s *Sender) Pass(w io.Writer, suspect map[Inode]bool) (Sent, error) {
	buffered := bufio.NewWriterSize(w, 1<<20)
	s.pass++
	if s.Seen != nil {
		s.Seen.catchUp()
	}
	p := &pass{Sender: s, out: gob.NewEncoder(buffered), suspect: suspect, buf: make([]byte, batch)}
	for tree, root := range s.Trees {
		p.tree, p.links, p.resent = tree, map[Inode]string{}, map[string]bool{}
		if err := p.visit(int(root.Root.Fd()), "", "."); err != nil {
			return p.sent, err
		}
		var gone []string
		for path, k := range s.known[tree] {
			if k.pass != s.pass {
				gone = append(gone, path)
			}
		}
		for _, path := range gone {
			// What was below a directory that is gone, or is a link now, went with it. Asking for it by its old path
			// could reach through that link and remove something else.
			parent := s.known[tree][filepath.Dir(path)]
			if parent != nil && parent.pass == s.pass && parent.mode&unix.S_IFMT == unix.S_IFDIR {
				if err := p.out.Encode(entry{Op: opRemove, Tree: tree, Path: path}); err != nil {
					return p.sent, err
				}
			}
		}
		for _, path := range gone {
			delete(s.known[tree], path)
		}
	}
	if err := p.out.Encode(entry{Op: opEnd}); err != nil {
		return p.sent, err
	}
	return p.sent, buffered.Flush()
}

func gone(err error) bool { return errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) }

func (p *pass) named(path string) string { return filepath.Join(p.Trees[p.tree].Name, path) }

// visit looks at what has this name in an open directory. No name means the directory itself.
func (p *pass) visit(dir int, name, path string) error {
	sure := time.Now().Add(-tooRecent).UnixNano()
	if !p.Landed.IsZero() {
		sure = min(p.Landed.Add(-aTick).UnixNano(), time.Now().Add(-aSecond).UnixNano())
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW|unix.AT_EMPTY_PATH); err != nil {
		if gone(err) {
			return nil // it went away between the listing and now; the next pass tells the other side
		}
		return fmt.Errorf("%s: %w", p.named(path), err)
	}
	kind := st.Mode & unix.S_IFMT
	if kind == unix.S_IFSOCK {
		return nil // CRIU makes the sockets a program listens on; the others are leftovers nobody answers
	}
	before := p.known[p.tree][path]
	now := &known{Inode: Inode{uint64(st.Dev), st.Ino}, size: st.Size, mode: st.Mode, ctime: st.Ctim.Nano(), sure: sure, pass: p.pass}
	same := before != nil && before.Inode == now.Inode && before.size == now.size && before.mode == now.mode &&
		before.ctime == now.ctime && before.ctime < before.sure && !p.suspect[now.Inode] && !(before.followed && p.Seen.touched(owner{p.tree, before.Inode})) &&
		!(kind == unix.S_IFREG && p.keepsQuiet(dir, name, now.Dev))
	if before != nil && before.mode&unix.S_IFMT == kind && before.linkedWith == "" {
		now.sums = before.sums
		if before.Inode == now.Inode {
			now.followed, now.born = before.followed, before.born
		}
	}
	p.known[p.tree][path] = now
	if st.Nlink > 1 && kind == unix.S_IFREG {
		first, seen := p.links[now.Inode]
		if seen {
			now.linkedWith, now.sums = first, nil // its content is kept under that name
			if same && before.linkedWith == first && !p.resent[first] {
				return nil
			}
			return p.out.Encode(p.entry(opLink, path, &st, first))
		}
		p.links[now.Inode] = path
	}
	same = same && before.linkedWith == ""
	if same && kind != unix.S_IFDIR && !(kind == unix.S_IFREG && p.Still && p.Doubt) {
		return nil
	}
	if kind != unix.S_IFDIR && kind != unix.S_IFREG && kind != unix.S_IFLNK {
		return p.out.Encode(p.entry(opNode, path, &st, ""))
	}
	// Its content is needed. From here on it is held, and what is held stays what it is, whatever gets its name.
	fd, err := hold(dir, name)
	if err == nil {
		defer unix.Close(fd)
		var held unix.Stat_t
		if err = unix.Fstat(fd, &held); err == nil && (held.Ino != st.Ino || held.Dev != st.Dev || held.Mode&unix.S_IFMT != kind) {
			err = fs.ErrNotExist
		}
		st = held
	}
	if gone(err) {
		p.went(path, before)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", p.named(path), err)
	}
	now.size, now.mode, now.ctime = st.Size, st.Mode, st.Ctim.Nano()
	switch kind {
	case unix.S_IFDIR:
		names, attributes, err := list(fd)
		if gone(err) {
			p.went(path, before)
			return nil
		} else if err != nil {
			return fmt.Errorf("%s: %w", p.named(path), err)
		}
		if !same {
			e := p.entry(opDir, path, &st, "")
			e.Xattrs = attributes
			if err := p.out.Encode(e); err != nil {
				return err
			}
		}
		for _, name := range names {
			if err := p.visit(fd, name, filepath.Join(path, name)); err != nil {
				return err
			}
		}
		return nil
	case unix.S_IFREG:
		p.resent[path] = true
		return p.file(fd, path, &st, now, same)
	}
	to := make([]byte, unix.PathMax)
	n, err := unix.Readlinkat(fd, "", to)
	if err != nil {
		return fmt.Errorf("%s: %w", p.named(path), err)
	}
	return p.out.Encode(p.entry(opSymlink, path, &st, string(to[:n])))
}

// telling are the file systems that change a file's times with the first write through a mapping. An overlay passes that on.
var telling = []int64{unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.F2FS_SUPER_MAGIC, unix.OVERLAYFS_SUPER_MAGIC}

// keepsQuiet says that a file system may not do that. In one that lives in memory, a page that was read first can be written without
// anybody noticing, and no time changes. The program may have mapped the file for a moment, between two looks. So all files in there are
// compared each time.
func (p *pass) keepsQuiet(dir int, name string, dev uint64) bool {
	if is, known := p.quiet[dev]; known {
		return is
	}
	fd, err := hold(dir, name)
	if err != nil {
		return true // it is gone, or it says itself why it cannot be read
	}
	defer unix.Close(fd)
	var fs unix.Statfs_t
	if unix.Fstatfs(fd, &fs) != nil {
		return true
	}
	p.quiet[dev] = !slices.Contains(telling, int64(fs.Type))
	return p.quiet[dev]
}

// hold gets hold of a file without opening it, which could wait, or do something, if it were a pipe or a device by now.
func hold(dir int, name string) (int, error) {
	if name == "" {
		return unix.FcntlInt(uintptr(dir), unix.F_DUPFD_CLOEXEC, 0)
	}
	return unix.Openat(dir, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func (p *pass) entry(what op, path string, st *unix.Stat_t, link string) entry {
	return entry{Op: what, Tree: p.tree, Path: path, Mode: st.Mode, UID: st.Uid, GID: st.Gid, Size: st.Size, MTime: st.Mtim.Nano(), Rdev: uint64(st.Rdev), Link: link}
}

// went is for what went away just now. The other side may have an older one, which the next pass has to remove.
func (p *pass) went(path string, before *known) {
	delete(p.known[p.tree], path)
	if before != nil {
		before.pass = p.pass
		p.known[p.tree][path] = before
	}
}

// list reads a directory. It closes it again, or as many would be open as the tree is deep, twice.
func list(dir int) (names []string, attributes map[string][]byte, err error) {
	open, err := unix.Openat(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(open), ".")
	defer f.Close()
	names, err = f.Readdirnames(-1)
	slices.Sort(names) // so that of several names of one file the same one is always the first
	return names, xattrsOf(open), err
}

var zeros [block]byte

func (p *pass) file(held int, path string, st *unix.Stat_t, now *known, same bool) error {
	f, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", held)) // the same file, and to read now
	if err != nil {
		return fmt.Errorf("%s: %w", p.named(path), err)
	}
	defer f.Close()
	e := p.entry(opFile, path, st, "")
	e.Xattrs, e.Fresh = xattrsOf(int(f.Fd())), now.sums == nil
	if err := p.out.Encode(e); err != nil {
		return err
	}
	p.sent.Files++
	old, at := now.sums, int64(0)
	sums := make([]uint64, 0, len(old))
	empty := maphash.Bytes(p.seed, zeros[:])
	written, known := p.follow(f, st, now)
	believed := func(i int) bool { return false }
	if p.Still && p.Doubt {
		parts, sure := written, known
		written, known = nil, false
		believed = func(i int) bool { return same || sure && i < len(old)-1 && !parts[int64(i)] }
	}
	for {
		if known {
			// Up to the next block that was written, all is as it was. What is behind the old end is new.
			for i := len(sums); i < len(old)-1 && !written[int64(i)]; i++ {
				sums, at = append(sums, old[i]), at+block
			}
			if _, err := f.Seek(at, io.SeekStart); err != nil {
				return fmt.Errorf("%s: %w", p.named(path), err)
			}
		}
		most := block
		for i := int64(len(sums)) + 1; most < batch && (!known || written[i] || i >= int64(len(old))-1); i++ {
			most += block
		}
		n, err := io.ReadFull(f, p.buf[:most])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return fmt.Errorf("%s: %w", p.named(path), err)
		}
		p.sent.Read += int64(n)
		if p.Pace != nil {
			p.Pace(n)
		}
		start := -1 // the first of a run of blocks to send together
		flush := func(end int) error {
			if start < 0 {
				return nil
			}
			data := p.buf[start:end]
			p.sent.Bytes += int64(len(data))
			d := entry{Op: opData, At: at + int64(start), Data: data}
			start = -1
			return p.out.Encode(d)
		}
		for off := 0; off < n; off += block {
			end := min(off+block, n)
			sum := maphash.Bytes(p.seed, p.buf[off:end])
			i := len(sums)
			sums = append(sums, sum)
			unchanged := i < len(old) && old[i] == sum
			if !unchanged && believed(i) && !slices.Contains(p.sent.Missed, p.named(path)) {
				p.sent.Missed = append(p.sent.Missed, p.named(path))
			}
			hole := !unchanged && end-off == block && sum == empty
			if unchanged || hole {
				if err := flush(off); err != nil {
					return err
				}
				if hole && i < len(old) {
					if err := p.out.Encode(entry{Op: opZero, At: at + int64(off), Size: block}); err != nil {
						return err
					}
				}
			} else if start < 0 {
				start = off
			}
		}
		if err := flush(n); err != nil {
			return err
		}
		at += int64(n)
		if err != nil {
			break
		}
	}
	if now.sums = sums; at >= large && !now.followed && !p.Still {
		p.sent.Whole += at
	}
	e.Op, e.Size = opFileEnd, at
	return p.out.Encode(e)
}

// follow says which blocks of a file were written since the last pass, if that is known, and sees to it that it is next time.
func (p *pass) follow(f *os.File, st *unix.Stat_t, now *known) (map[int64]bool, bool) {
	was := now.followed
	now.followed = false
	if p.Seen == nil || st.Size < large || st.Nlink != 1 {
		return nil, false
	}
	fd := int(f.Fd())
	born, ok := followable(fd)
	if !ok {
		return nil, false
	}
	was = was && now.born == born && now.sums != nil
	if p.Still {
		if !was {
			return nil, false
		}
		return p.Seen.take(owner{p.tree, now.Inode})
	}
	written, known := p.Seen.take(owner{p.tree, now.Inode})
	if !was {
		if p.Seen.add(owner{p.tree, now.Inode}) != nil {
			return nil, false
		}
	}
	// From here on, whatever is written is heard of. If the kernel is cutting something out of the file just now, it holds the
	// file's lock until that is done, and this question waits for the same lock.
	unix.Seek(fd, 0, unix.SEEK_DATA)
	if _, err := unix.Seek(fd, 0, unix.SEEK_SET); err != nil || clean(fd, p.Pace) != nil {
		return nil, false
	}
	now.followed, now.born = true, born
	return written, known && was
}

func xattrsOf(fd int) map[string][]byte {
	return attributes(func(to []byte) (int, error) { return unix.Flistxattr(fd, to) }, func(name string, to []byte) (int, error) { return unix.Fgetxattr(fd, name, to) })
}

func xattrs(path string) map[string][]byte {
	return attributes(func(to []byte) (int, error) { return unix.Llistxattr(path, to) }, func(name string, to []byte) (int, error) { return unix.Lgetxattr(path, name, to) })
}

func attributes(list func([]byte) (int, error), get func(string, []byte) (int, error)) map[string][]byte {
	names := make([]byte, 4096)
	n, err := list(names)
	if err == unix.ERANGE {
		names = make([]byte, 64<<10) // more than that no file can have
		n, err = list(names)
	}
	if err != nil || n == 0 {
		return nil
	}
	found := map[string][]byte{}
	for start, i := 0, 0; i < n; i++ {
		if names[i] != 0 {
			continue
		}
		name := string(names[start:i])
		start = i + 1
		value := make([]byte, 64<<10)
		if size, err := get(name, value); err == nil {
			found[name] = value[:size]
		}
	}
	return found
}
