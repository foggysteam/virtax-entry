package land

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// When the copy is released it runs already, and may be a database that writes as fast as the disk can. A new file would need the
// file system's journal, and that has to write what the database has written before it, which can take seconds. The copy would be
// silent for as long. So there is a place for this one note beforehand, and to write over it needs nothing but the disk.
const aBlock = 4096

func makePlace() error {
	f, err := os.OpenFile(at("released"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(make([]byte, aBlock)); err != nil {
		return err
	}
	return f.Sync()
}

func noteOf(move string) []byte { return fmt.Appendf(nil, "released %s\n", move) }

// noteReleased returns when the disk has it.
func noteReleased(move string) error {
	fd, err := unix.Open(at("released"), unix.O_WRONLY|unix.O_DIRECT|unix.O_DSYNC|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	block, err := unix.Mmap(-1, 0, aBlock, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS) // which begins at a page, as it has to
	if err != nil {
		return err
	}
	defer unix.Munmap(block)
	copy(block, noteOf(move))
	if n, err := unix.Pwrite(fd, block, 0); err != nil {
		return err
	} else if n != aBlock {
		return fmt.Errorf("only %d bytes were written", n)
	}
	return nil
}

// known is the state as the disk has it.
func known() (*state, error) {
	raw, err := os.ReadFile(at("state.json"))
	if err != nil {
		return nil, err
	}
	s := &state{}
	if err := json.Unmarshal(raw, s); err != nil {
		return nil, err
	}
	if !s.Released && s.Move != "" {
		note, _ := os.ReadFile(at("released"))
		s.Released = bytes.HasPrefix(note, noteOf(s.Move))
	}
	return s, nil
}
