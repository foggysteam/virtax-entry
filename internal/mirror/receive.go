package mirror

import (
	"bufio"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Receive applies one pass to the trees under roots, one root for each of the sender's trees.
func Receive(r io.Reader, roots []string) error {
	in := gob.NewDecoder(bufio.NewReaderSize(r, 1<<20))
	var file *os.File
	defer func() {
		if file != nil {
			file.Close()
		}
	}()
	type stamp struct {
		path  string
		mtime int64
	}
	var dirs []stamp // their times are set last, because filling a directory changes them
	kept := map[string]bool{}
	for {
		var e entry
		if err := in.Decode(&e); err != nil {
			return fmt.Errorf("the stream of files broke off: %w", err)
		}
		if e.Op == opEnd {
			for i := len(dirs) - 1; i >= 0; i-- {
				if err := touch(dirs[i].path, dirs[i].mtime); err != nil && !gone(err) {
					return err
				}
			}
			return nil
		}
		if e.Tree < 0 || e.Tree >= len(roots) || !filepath.IsLocal(e.Path) && e.Path != "" || e.Link != "" && e.Op == opLink && !filepath.IsLocal(e.Link) {
			return fmt.Errorf("refused the path %q of tree %d", e.Path, e.Tree)
		}
		path := filepath.Join(roots[e.Tree], e.Path)
		// A link that is made anew changes the time of a directory in which nothing has changed on the other side.
		if in := filepath.Dir(path); path != roots[e.Tree] && !kept[in] {
			var st unix.Stat_t
			if kept[in] = true; unix.Lstat(in, &st) == nil {
				dirs = append(dirs, stamp{in, st.Mtim.Nano()})
			}
		}
		var err error
		switch e.Op {
		case opDir:
			if st, serr := os.Lstat(path); serr == nil && !st.IsDir() {
				err = os.Remove(path)
			}
			if err == nil {
				err = os.MkdirAll(path, 0o700)
			}
			if err == nil {
				err = own(path, e)
			}
			dirs, kept[path] = append(dirs, stamp{path, e.MTime}), true
		case opFile:
			// Its old content stays until the end, because a block that did not change is not sent. Not even the size that
			// the sender saw first may cut it: a program that writes the file anew makes it empty for a moment.
			if file, err = open(path); err == nil && e.Fresh {
				err = file.Truncate(0)
			}
		case opData:
			_, err = file.WriteAt(e.Data, e.At)
		case opZero:
			err = unix.Fallocate(int(file.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, e.At, e.Size)
			if errors.Is(err, unix.EOPNOTSUPP) {
				_, err = file.WriteAt(make([]byte, e.Size), e.At)
			}
		case opFileEnd:
			err = file.Truncate(e.Size)
			if cerr := file.Close(); err == nil {
				err = cerr
			}
			file = nil
			if err == nil {
				err = own(path, e)
			}
			if err == nil {
				err = touch(path, e.MTime)
			}
		case opSymlink:
			if err = clear(path); err == nil {
				if err = os.Symlink(e.Link, path); err == nil {
					err = own(path, e)
				}
				if err == nil {
					err = touch(path, e.MTime)
				}
			}
		case opLink:
			if err = clear(path); err == nil {
				err = os.Link(filepath.Join(roots[e.Tree], e.Link), path)
			}
		case opNode:
			if err = clear(path); err == nil {
				if err = unix.Mknod(path, e.Mode, int(e.Rdev)); err == nil {
					err = own(path, e)
				}
				if err == nil {
					err = touch(path, e.MTime)
				}
			}
		case opRemove:
			err = clear(path)
		default:
			err = fmt.Errorf("unknown operation %d", e.Op)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
}

func open(path string) (*os.File, error) {
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		if err := clear(path); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil || st.Nlink == 1 {
		return f, err
	}
	// Other names lead to this content. They may no longer do so on the other side, so this name gets its own copy, and
	// the sender links again what still belongs together.
	defer f.Close()
	apart, err := os.CreateTemp(filepath.Dir(path), ".transplant-*")
	if err != nil {
		return nil, err
	}
	if _, err = io.Copy(apart, f); err == nil {
		err = os.Rename(apart.Name(), path)
	}
	if err != nil {
		apart.Close()
		os.Remove(apart.Name())
		return nil, err
	}
	return apart, nil
}

func clear(path string) error {
	if err := os.RemoveAll(path); err != nil && !gone(err) {
		return err
	}
	return nil
}

// own sets owner, mode and attributes, in this order: a change of owner clears the set-user-id bit and file capabilities.
func own(path string, e entry) error {
	if err := os.Lchown(path, int(e.UID), int(e.GID)); err != nil {
		return err
	}
	if e.Mode&unix.S_IFMT != unix.S_IFLNK {
		if err := unix.Chmod(path, e.Mode&0o7777); err != nil {
			return err
		}
	}
	for name := range xattrs(path) {
		if _, still := e.Xattrs[name]; !still {
			unix.Lremovexattr(path, name)
		}
	}
	for name, value := range e.Xattrs {
		if err := unix.Lsetxattr(path, name, value, 0); err != nil && !errors.Is(err, unix.EOPNOTSUPP) {
			return fmt.Errorf("attribute %s: %w", name, err)
		}
	}
	return nil
}

func touch(path string, mtime int64) error {
	ts := unix.NsecToTimespec(mtime)
	return unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}
