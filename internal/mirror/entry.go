// Package mirror copies directory trees to another host while programs write to them, then once more, quickly, when they
// stand still. Each pass sends only what changed since the one before, in blocks.
package mirror

type op byte

const (
	opDir op = iota + 1
	opFile
	opData
	opZero
	opFileEnd
	opSymlink
	opLink
	opNode
	opRemove
	opEnd
)

// entry is one message of the stream. Tree and Path say where; At and Data belong to file content.
type entry struct {
	Op     op
	Tree   int
	Path   string
	Mode   uint32
	UID    uint32
	GID    uint32
	Size   int64
	MTime  int64
	Rdev   uint64
	Link   string
	Xattrs map[string][]byte
	At     int64
	Fresh  bool // of a file: the sender does not know what the other side has under this name, so it starts empty
	Data   []byte
}

const (
	block = 16 << 10 // a page of MySQL's, and two of Postgres'. What a database writes here and there should not take much more along
	batch = 1 << 20
)
