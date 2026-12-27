// Package ckpt reads and fits CRIU's image files. An image is a magic number followed by protobuf messages, each after its
// length. Fields are found by number and everything else is copied through untouched, so an image keeps what this code
// does not know about.
package ckpt

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"

	"transplant/internal/wire"
)

const (
	magicCommon  = 0x54564319
	magicService = 0x55105940
)

var errShort = errors.New("the image ends in the middle of a field")

type field struct {
	num   int
	whole []byte // tag, length and content
	body  []byte // the content of a length-delimited field
	value uint64 // the value of a varint
}

func fields(message []byte) ([]field, error) {
	var found []field
	for rest := message; len(rest) > 0; {
		tag, n := binary.Uvarint(rest)
		if n <= 0 {
			return nil, errShort
		}
		f, at := field{num: int(tag >> 3)}, n
		switch tag & 7 {
		case 0:
			v, n := binary.Uvarint(rest[at:])
			if n <= 0 {
				return nil, errShort
			}
			f.value, at = v, at+n
		case 1:
			at += 8
		case 5:
			at += 4
		case 2:
			size, n := binary.Uvarint(rest[at:])
			if n <= 0 || size > uint64(len(rest)-at-n) {
				return nil, errShort
			}
			at += n
			f.body, at = rest[at:at+int(size)], at+int(size)
		default:
			return nil, fmt.Errorf("field %d has an unknown type %d", f.num, tag&7)
		}
		if at > len(rest) {
			return nil, errShort
		}
		f.whole, rest = rest[:at], rest[at:]
		found = append(found, f)
	}
	return found, nil
}

// without removes the field at the end of path. The numbers before it lead there through nested messages.
func without(message []byte, path ...int) ([]byte, error) {
	all, err := fields(message)
	if err != nil {
		return nil, err
	}
	var out []byte
	for _, f := range all {
		switch {
		case f.num != path[0]:
			out = append(out, f.whole...)
		case len(path) > 1:
			inner, err := without(f.body, path[1:]...)
			if err != nil {
				return nil, err
			}
			out = binary.AppendUvarint(out, uint64(f.num)<<3|2)
			out = binary.AppendUvarint(out, uint64(len(inner)))
			out = append(out, inner...)
		}
	}
	return out, nil
}

func text(message []byte, path ...int) string {
	all, _ := fields(message)
	for _, f := range all {
		if f.num == path[0] {
			if len(path) == 1 {
				return string(f.body)
			}
			return text(f.body, path[1:]...)
		}
	}
	return ""
}

type image struct {
	head    []byte
	entries [][]byte
}

func read(path string) (*image, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	head := 4
	if len(raw) >= 8 {
		if m := binary.LittleEndian.Uint32(raw); m == magicCommon || m == magicService {
			head = 8
		}
	}
	if len(raw) < head {
		return nil, fmt.Errorf("%s: %w", path, errShort)
	}
	img := &image{head: raw[:head]}
	for rest := raw[head:]; len(rest) > 0; {
		if len(rest) < 4 {
			return nil, fmt.Errorf("%s: %w", path, errShort)
		}
		size := int(binary.LittleEndian.Uint32(rest))
		if size > len(rest)-4 {
			return nil, fmt.Errorf("%s: %w", path, errShort)
		}
		img.entries, rest = append(img.entries, rest[4:4+size]), rest[4+size:]
	}
	return img, nil
}

// first reads only the first entry. What a connection had on its way follows it as it is.
func first(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	head := make([]byte, 64<<10)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	if head = head[:n]; n < 12 || int(binary.LittleEndian.Uint32(head[8:])) > n-12 {
		return nil, fmt.Errorf("%s: %w", path, errShort)
	}
	return head[12:][:binary.LittleEndian.Uint32(head[8:])], nil
}

func (img *image) write(path string) error {
	out := append([]byte{}, img.head...)
	for _, e := range img.entries {
		out = binary.LittleEndian.AppendUint32(out, uint32(len(e)))
		out = append(out, e...)
	}
	return os.WriteFile(path, out, 0o600)
}

// Fit changes a checkpoint so that a kernel without AppArmor, or without some of the /proc and /sys paths Docker masks,
// takes it. It returns what it changed. A mask over a path that does not exist hides nothing, so nothing is lost by it.
func Fit(dir string, apparmor bool, missing map[string]bool) ([]string, error) {
	var did []string
	each := func(pattern string, change func(*image) (bool, error)) error {
		paths, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, path := range paths {
			img, err := read(path)
			if err != nil {
				return err
			}
			changed, err := change(img)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			if changed {
				if err := img.write(path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	const mountpoint, lsmtype, threadCore, creds, profile, sockcreate = 7, 6, 5, 10, 15, 16
	err := each("mountpoints-*.img", func(img *image) (bool, error) {
		kept := img.entries[:0:0]
		for _, e := range img.entries {
			// CRIU writes the path with a leading dot in some versions and without it in others.
			at := text(e, mountpoint)
			for len(at) > 0 && at[0] == '.' {
				at = at[1:]
			}
			if missing[at] {
				did = append(did, "no mask over "+at+", which this kernel does not have")
				continue
			}
			kept = append(kept, e)
		}
		changed := len(kept) != len(img.entries)
		img.entries = kept
		return changed, nil
	})
	if err != nil || apparmor {
		return did, err
	}
	err = each("inventory.img", func(img *image) (_ bool, err error) {
		img.entries[0], err = without(img.entries[0], lsmtype)
		return true, err
	})
	if err != nil {
		return did, err
	}
	labels := map[string]bool{}
	err = each("core-*.img", func(img *image) (bool, error) {
		label := text(img.entries[0], threadCore, creds, profile)
		if label == "" {
			return false, nil
		}
		if !labels[label] {
			labels[label] = true
			did = append(did, "no AppArmor profile "+label+", which this kernel cannot enforce")
		}
		e, err := without(img.entries[0], threadCore, creds, profile)
		if err == nil {
			e, err = without(e, threadCore, creds, sockcreate)
		}
		img.entries[0] = e
		return true, err
	})
	return did, err
}

// Processes is how many processes the checkpoint in dir holds.
func Processes(dir string) (int, error) {
	img, err := read(filepath.Join(dir, "pstree.img"))
	if err != nil {
		return 0, err
	}
	return len(img.entries), nil
}

// Dumped is what CRIU measured while it wrote the checkpoint in dir.
type Dumped struct {
	Pages    uint64 // written in this round
	FrozenUS uint64 // how long the processes stood still for it, in microseconds
}

func Stats(dir string) (Dumped, error) {
	var d Dumped
	img, err := read(filepath.Join(dir, "stats-dump"))
	if err != nil {
		return d, err
	}
	if len(img.entries) == 0 {
		return d, errShort
	}
	outer, err := fields(img.entries[0])
	if err != nil {
		return d, err
	}
	for _, o := range outer {
		if o.num != 1 {
			continue
		}
		inner, err := fields(o.body)
		if err != nil {
			return d, err
		}
		for _, f := range inner {
			switch f.num {
			case 1, 2: // stopping them, and then holding them
				d.FrozenUS += f.value
			case 7, 14:
				d.Pages += f.value
			}
		}
	}
	return d, nil
}

// Waiting finds the connections in the checkpoint in dir on which the last that came from the other side was data. When it
// has got an answer it says so, with a segment that carries none. So these wait for an answer, or for nothing any more.
// One byte back is where the kernel puts that mark itself when a dump lets go of a connection that goes on, as after a
// rehearsal or a fork. It says nothing then, and only the time of the last data does.
func Waiting(dir string) ([]wire.Ends, error) {
	img, err := read(filepath.Join(dir, "files.img"))
	if err != nil {
		return nil, err
	}
	var all []wire.Ends
	for _, entry := range img.entries {
		file, err := fields(entry)
		if err != nil {
			return nil, err
		}
		for _, f := range file {
			if f.num != 4 { // no socket of IPv4 or IPv6
				continue
			}
			socket, err := fields(f.body)
			if err != nil {
				return nil, err
			}
			var ino, state, here, there uint64
			var from, to []byte
			for _, f := range socket {
				switch f.num {
				case 2:
					ino = f.value
				case 6:
					state = f.value
				case 7:
					here = f.value
				case 8:
					there = f.value
				case 11:
					from = binary.LittleEndian.AppendUint32(from, uint32(f.value))
				case 12:
					to = binary.LittleEndian.AppendUint32(to, uint32(f.value))
				}
			}
			const established = 1
			if state != established {
				continue
			}
			stream, err := first(filepath.Join(dir, fmt.Sprintf("tcp-stream-%x.img", ino)))
			if errors.Is(err, os.ErrNotExist) { // UDP
				continue
			} else if err != nil {
				return nil, err
			}
			tcp, err := fields(stream)
			if err != nil {
				return nil, err
			}
			var expects, last uint64 // the next byte, and where the last segment that said something new began
			for _, f := range tcp {
				switch f.num {
				case 2:
					expects = f.value
				case 13:
					last = f.value
				}
			}
			src, ok1 := netip.AddrFromSlice(from)
			dst, ok2 := netip.AddrFromSlice(to)
			if last != expects && last != uint64(uint32(expects-1)) && ok1 && ok2 {
				all = append(all, wire.Ends{Here: netip.AddrPortFrom(src.Unmap(), uint16(here)), There: netip.AddrPortFrom(dst.Unmap(), uint16(there))})
			}
		}
	}
	return all, nil
}
