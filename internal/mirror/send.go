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
	"time"

	"golang.org/x/sys/unix"
)

// A file written twice within one tick of the kernel's clock keeps one change time. So a file that changed this shortly
// before it was looked at is compared again in the next pass, whatever its times say.
const tooRecent = time.Second

type known struct {
	ino, dev   uint64
	size       int64
	mode       uint32
	ctime      int64
	taken      int64
	sums       []uint64
	pass       int
	linkedWith string
}

type inode struct{ dev, ino uint64 }

// Sender remembers what the other side has.
type Sender struct {
	Trees []string // a directory each, or a single file
	Skip  func(path string) bool
	Pace  func(bytes int) // called after so much was read. It returns when the copy may go on

	known []map[string]*known
	seed  maphash.Seed
	pass  int
}

func NewSender(trees ...string) *Sender {
	s := &Sender{Trees: trees, seed: maphash.MakeSeed()}
	for range trees {
		s.known = append(s.known, map[string]*known{})
	}
	return s
}

// Sent is what one pass cost.
type Sent struct {
	Files int
	Bytes int64
}

type pass struct {
	*Sender
	out     *gob.Encoder
	tree    int
	links   map[inode]string
	resent  map[string]bool // files sent again in this pass: what was linked to them has to be linked again
	suspect map[string]bool
	sent    Sent
	buf     []byte
}

// Pass sends what changed since the last one. Files in suspect (full paths, under a tree) are compared block by block even
// when their times did not change: that is how a file is caught that a program writes through a shared mapping.
func (s *Sender) Pass(w io.Writer, suspect map[string]bool) (Sent, error) {
	buffered := bufio.NewWriterSize(w, 1<<20)
	s.pass++
	p := &pass{Sender: s, out: gob.NewEncoder(buffered), suspect: suspect, buf: make([]byte, batch)}
	for tree, root := range s.Trees {
		p.tree, p.links, p.resent = tree, map[inode]string{}, map[string]bool{}
		if err := p.visit(root, "."); err != nil {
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

func (p *pass) visit(root, path string) error {
	full := filepath.Join(root, path)
	if p.Skip != nil && p.Skip(full) {
		return nil
	}
	taken := time.Now().UnixNano()
	var st unix.Stat_t
	if err := unix.Lstat(full, &st); err != nil {
		if gone(err) {
			return nil // it went away between the listing and now; the next pass tells the other side
		}
		return fmt.Errorf("%s: %w", full, err)
	}
	before := p.known[p.tree][path]
	now := &known{ino: st.Ino, dev: uint64(st.Dev), size: st.Size, mode: st.Mode, ctime: st.Ctim.Nano(), taken: taken, pass: p.pass}
	same := before != nil && before.ino == now.ino && before.dev == now.dev && before.size == now.size && before.mode == now.mode &&
		before.ctime == now.ctime && before.ctime < before.taken-int64(tooRecent) && !p.suspect[full]
	if before != nil && before.mode&unix.S_IFMT == now.mode&unix.S_IFMT && before.linkedWith == "" {
		now.sums = before.sums
	}
	e := entry{Tree: p.tree, Path: path, Mode: st.Mode, UID: st.Uid, GID: st.Gid, Size: st.Size, MTime: st.Mtim.Nano(), Rdev: uint64(st.Rdev)}
	kind := st.Mode & unix.S_IFMT
	if kind == unix.S_IFSOCK {
		return nil // CRIU makes the sockets a program listens on; the others are leftovers nobody answers
	}
	p.known[p.tree][path] = now
	if kind == unix.S_IFDIR {
		if !same {
			e.Op, e.Xattrs = opDir, xattrs(full)
			if err := p.out.Encode(e); err != nil {
				return err
			}
		}
		list, err := os.ReadDir(full)
		if err != nil && !gone(err) {
			return err
		}
		for _, child := range list {
			if err := p.visit(root, filepath.Join(path, child.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	if st.Nlink > 1 && kind == unix.S_IFREG {
		first, seen := p.links[inode{uint64(st.Dev), st.Ino}]
		if seen {
			now.linkedWith, now.sums = first, nil // its content is kept under that name
			if same && before.linkedWith == first && !p.resent[first] {
				return nil
			}
			e.Op, e.Link = opLink, first
			return p.out.Encode(e)
		}
		p.links[inode{uint64(st.Dev), st.Ino}] = path
	}
	if same && before.linkedWith == "" {
		return nil
	}
	switch kind {
	case unix.S_IFREG:
		p.resent[path] = true
		return p.file(full, e, now, before)
	case unix.S_IFLNK:
		target, err := os.Readlink(full)
		if err != nil {
			if gone(err) {
				return nil
			}
			return err
		}
		e.Op, e.Link = opSymlink, target
	default:
		e.Op = opNode
	}
	return p.out.Encode(e)
}

var zeros [block]byte

func (p *pass) file(full string, e entry, now, before *known) error {
	f, err := os.Open(full)
	if err != nil {
		if gone(err) {
			// It went away just now. The other side may have an older one, which the next pass has to remove.
			delete(p.known[p.tree], e.Path)
			if before != nil {
				before.pass = p.pass
				p.known[p.tree][e.Path] = before
			}
			return nil
		}
		return err
	}
	defer f.Close()
	e.Op, e.Xattrs, e.Fresh = opFile, xattrs(full), now.sums == nil
	if err := p.out.Encode(e); err != nil {
		return err
	}
	p.sent.Files++
	old, at := now.sums, int64(0)
	sums := make([]uint64, 0, len(old))
	empty := maphash.Bytes(p.seed, zeros[:])
	for {
		n, err := io.ReadFull(f, p.buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return fmt.Errorf("%s: %w", full, err)
		}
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
	now.sums = sums
	e.Op, e.Size = opFileEnd, at
	return p.out.Encode(e)
}

func xattrs(path string) map[string][]byte {
	names := make([]byte, 4096)
	n, err := unix.Llistxattr(path, names)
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
		if size, err := unix.Lgetxattr(path, name, value); err == nil {
			found[name] = value[:size]
		}
	}
	return found
}
