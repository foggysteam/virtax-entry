package mover

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// listener gets the packets that a rule with "log group" shows, from the kernel itself.
type listener struct {
	*os.File
	raw syscall.RawConn
}

const (
	nfulnl        = 4 << 8 // NFNL_SUBSYS_ULOG
	nfulnlPacket  = nfulnl | 0
	nfulnlConfig  = nfulnl | 1
	attrCommand   = 1 // of a config message: 1 is to bind
	attrMode      = 2 // 2 is to copy the packet, up to a length
	attrThreshold = 5 // how many to collect before it tells
	attrPayload   = 9 // of a packet message
)

func attribute(kind uint16, body []byte) []byte {
	a := make([]byte, 4, 4+len(body)+3)
	binary.NativeEndian.PutUint16(a, uint16(4+len(body)))
	binary.NativeEndian.PutUint16(a[2:], kind)
	a = append(a, body...)
	return append(a, make([]byte, -len(a)&3)...)
}

func listen(group uint16) (*listener, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_NETFILTER)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*listener, error) {
		unix.Close(fd)
		return nil, fmt.Errorf("the kernel does not show packets: %w", err)
	}
	for _, body := range [][]byte{
		attribute(attrCommand, []byte{1}),
		append(attribute(attrMode, []byte{0, 0, 0, 128, 2, 0}), attribute(attrThreshold, []byte{0, 0, 0, 1})...),
	} {
		q := make([]byte, 16+4, 16+4+len(body))
		q = append(q, body...)
		binary.NativeEndian.PutUint32(q, uint32(len(q)))
		binary.NativeEndian.PutUint16(q[4:], nfulnlConfig)
		binary.NativeEndian.PutUint16(q[6:], unix.NLM_F_REQUEST|unix.NLM_F_ACK)
		binary.BigEndian.PutUint16(q[18:], group)
		if err := unix.Sendto(fd, q, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
			return fail(err)
		}
		for acknowledged := false; !acknowledged; { // packets may come before the answer
			buf := make([]byte, 8192)
			n, _, err := unix.Recvfrom(fd, buf, 0)
			if err != nil {
				return fail(err)
			}
			said, err := syscall.ParseNetlinkMessage(buf[:n])
			if err != nil {
				return fail(err)
			}
			for _, m := range said {
				if m.Header.Type == unix.NLMSG_ERROR && len(m.Data) >= 4 {
					if e := -int32(binary.NativeEndian.Uint32(m.Data)); e != 0 {
						return fail(unix.Errno(e))
					}
					acknowledged = true
				}
			}
		}
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		return fail(err)
	}
	f := os.NewFile(uintptr(fd), "nflog")
	raw, err := f.SyscallConn()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &listener{f, raw}, nil
}

// packets waits for some until then, and returns the beginning of each. Some may have been lost, and then there is an empty one.
func (l *listener) packets(until time.Time) ([][]byte, error) {
	l.SetReadDeadline(until)
	buf, n := make([]byte, 1<<16), 0
	var rerr error
	err := l.raw.Read(func(fd uintptr) bool {
		n, _, rerr = unix.Recvfrom(int(fd), buf, unix.MSG_DONTWAIT)
		return rerr != unix.EAGAIN
	})
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil, nil
	}
	if rerr == unix.ENOBUFS {
		return [][]byte{nil}, nil
	}
	if err = errors.Join(err, rerr); err != nil {
		return nil, err
	}
	said, err := syscall.ParseNetlinkMessage(buf[:n])
	if err != nil {
		return nil, err
	}
	var all [][]byte
	for _, m := range said {
		if m.Header.Type != nfulnlPacket || len(m.Data) < 4 {
			continue
		}
		for a := m.Data[4:]; len(a) >= 4; {
			size, kind := int(binary.NativeEndian.Uint16(a)), binary.NativeEndian.Uint16(a[2:])&0x7fff
			if size < 4 || size > len(a) {
				break
			}
			if kind == attrPayload {
				all = append(all, a[4:size])
			}
			a = a[min(len(a), (size+3)&^3):]
		}
	}
	return all, nil
}
