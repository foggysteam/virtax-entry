// Package wire is how the mover on the old host speaks to the agent inside the machine: one request per TCP connection, a
// length and then JSON, with the token both know. Some requests then hand the connection over to a stream.
package wire

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	Port    = 4787 // of the agent
	Tunnel  = 4789 // of the tunnels, where the old host reaches the machine at its own address
	largest = 16 << 20
)

type Request struct {
	Token string
	Op    string
	Args  json.RawMessage
}

type Reply struct {
	Error  string          `json:",omitempty"`
	Result json.RawMessage `json:",omitempty"`
}

func Write(w io.Writer, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...))
	return err
}

func Read(r io.Reader, into any) error {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(head[:])
	if size > largest {
		return fmt.Errorf("a message of %d bytes is too large", size)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return err
	}
	return json.Unmarshal(body, into)
}

// Hello is what the mover asks first, and Host what it learns from it.
type Hello struct {
	Masked []string // paths the container's runtime hides
	CPU    []string // what programs may have found that the processor can do
}

type Host struct {
	Kernel   string
	AppArmor bool
	Missing  []string // which of Masked this kernel does not have
	Lacks    []string // which of CPU this processor cannot do
	Disk     int64    // bytes free
	Memory   int64    // bytes free
}

// Tree is one directory or file that belongs to the container. Number 0 is its root file system.
type Tree struct {
	At     string // where the container sees it
	Memory int64  // more than 0: it is a file system in memory of this size, and must be one again
}

type Route struct{ To, Via string }

// Net is one network interface of the container, with the tunnel that carries it.
type Net struct {
	Name       string
	MAC        string
	MTU        int
	Address    string // with its prefix length
	Gateway    string
	GatewayMAC string
	Routes     []Route
	VNI        int
}

// Prepare is everything about the container that does not change while it is copied.
type Prepare struct {
	Move       string // which move this is: only it may release or drop what it brought
	Name       string
	Spec       json.RawMessage // the runtime's config.json
	Cgroup     string
	Trees      []Tree
	Nets       []Net
	Ports      []int
	OldHost    string              // where the tunnels lead
	Tunnel     int                 // their port, on both ends
	Machine    string              // this machine's own address: when it changes, this is a fork
	Private    []int               // ports that only this machine itself may reach: those that were not published to the outside
	Names      map[string][]string // addresses of the containers that Docker let this one find by name, if it did
	Restart    string              // Docker's restart policy
	Retries    int
	StopSignal int
}

type Files struct {
	Images bool // a checkpoint of this round, and not the container's own files
	Round  int
}

type Pages struct{ Round int }

// Warm says how much memory to fetch from the machine's host ahead of time, or how much of that to use now.
type Warm struct {
	Bytes int64
	Leave int64 // this much is to stay free for everything else
	Need  int64 // the restore will use this much: have it, even at the cost of files that are kept in memory
}

type Restore struct {
	Round   int
	Stdio   []string // what the container's first three descriptors were
	Unread  []Datagram
	Waiting []Ends // connections on which the other side spoke last
	Making  int64  // how much memory CRIU takes beside the processes' own
}

// Ends are those of a connection.
type Ends struct{ Here, There netip.AddrPort }

// Datagram is one that a UDP socket of the container had received, and the program not read yet.
type Datagram struct {
	From, To netip.AddrPort // To is what the socket is bound to
	Body     []byte
}

type Restored struct {
	Processes int
	Changed   []string // what had to be left behind for this kernel
	FitMS     int64
	RestoreMS int64
	DiskMS    int64 // how much longer its files took to reach the disk
}

// Which names the move that a release is about.
type Which struct{ Move string }

type Status struct {
	Move     string
	Name     string
	Running  bool
	Released bool
	Fork     bool
	PID      int
	Stuck    time.Duration // for so long the machine's disk has finished nothing, though something waits for it
}

// Idle is what a container that moved has been doing. Its processes may wait for a clock, so none of this says that it
// would miss nothing if it slept.
type Idle struct {
	Quiet  time.Duration // since something was said on any connection
	Asked  int           // connections on which the other side spoke last, and may wait for an answer
	Events uint64        // connections and datagrams, since ever
	CPU    time.Duration // that it used, since ever
	Direct int           // connections of those who came straight to the machine, and could not wake it
}

// Clients says by which way those come who are connected to a container that moved.
type Clients struct {
	Old map[string]int // by way of the old host: from which address, and how many connections
	New int            // straight to the machine
}

// Client reaches the agent of one machine.
type Client struct {
	Address string // host:port
	Token   string
	Patient bool // wait for as long as the machine takes no data, which it also does when its disk is slow

	Reach time.Duration // for how long it may give no sign of life. Nothing: silence
}

// A machine that died answers nothing. This bounds how long the mover waits before it knows.
const silence = 4 * time.Second

func (c Client) dial(ctx context.Context) (*net.TCPConn, error) {
	reach := cmp.Or(c.Reach, silence)
	d := net.Dialer{
		Timeout:         reach,
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: time.Second, Interval: time.Second, Count: int(reach/time.Second) - 1},
	}
	if !c.Patient {
		d.Control = func(_, _ string, raw syscall.RawConn) error {
			return raw.Control(func(fd uintptr) {
				unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(reach.Milliseconds()))
			})
		}
	}
	conn, err := d.DialContext(ctx, "tcp", c.Address)
	if err != nil {
		return nil, err
	}
	config, err := sealed(c.Token)
	if err != nil {
		return nil, err
	}
	t := tls.Client(conn, config)
	ctx, cancel := context.WithTimeout(ctx, reach)
	defer cancel()
	if err := t.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	return unwrap(t)
}

// Stream starts a request that takes the connection over. The agent has said it is ready when this returns.
func (c Client) Stream(ctx context.Context, op string, args any) (*net.TCPConn, error) {
	body, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("the machine's agent: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	if err = Write(conn, Request{Token: c.Token, Op: op, Args: body}); err == nil {
		err = Answer(conn, nil)
	}
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return conn, nil
}

// Call makes a request and waits for its answer.
func (c Client) Call(ctx context.Context, op string, args, result any) error {
	body, err := json.Marshal(args)
	if err != nil {
		return err
	}
	conn, err := c.dial(ctx)
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return fmt.Errorf("the machine's agent: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	if err = Write(conn, Request{Token: c.Token, Op: op, Args: body}); err == nil {
		err = Answer(conn, result)
	}
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

// Answer reads one reply.
func Answer(r io.Reader, result any) error {
	var reply Reply
	if err := Read(r, &reply); err != nil {
		return fmt.Errorf("no answer from the machine: %w", err)
	}
	if reply.Error != "" {
		return errors.New(reply.Error)
	}
	if result != nil {
		return json.Unmarshal(reply.Result, result)
	}
	return nil
}
