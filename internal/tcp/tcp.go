// Package tcp looks into connections of programs that are frozen, and speaks for a side that cannot speak now.
package tcp

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Connection is one TCP connection as one of its sides knows it.
type Connection struct {
	Here, There netip.AddrPort
	Acked       uint32 // up to here the other side has confirmed what it was sent
	Next        uint32 // the next byte to send has this number
	Unsaid      int    // so many bytes were written that the other side has not confirmed, sent or not
	Expects     uint32 // and the next one to receive this
	Window      uint16 // how much more it takes, in the form that packets say it
	Asked       bool   // the other side spoke last, so it may wait for an answer
	Silent      bool   // nothing was said on it since it was opened or restored, so Asked is not known
	Quiet       time.Duration
}

const (
	FIN, SYN, RST, PSH, ACK = 1, 2, 4, 8, 16

	closed, listen = 7, 10

	noQueue, toReceive, toSend = 0, 1, 2 // for TCP_REPAIR_QUEUE
)

// Info is what the kernel tells of a connection.
type Info unix.TCPInfo

// Read takes it out of a message of the kernel, which may be shorter or longer than what is known here.
func (i *Info) Read(raw []byte) bool {
	return copy(unsafe.Slice((*byte)(unsafe.Pointer(i)), unsafe.Sizeof(*i)), raw) >= int(unsafe.Offsetof(i.Last_ack_recv))
}

// Asked says whether the other side spoke last, so that it may wait for an answer.
func (i *Info) Asked() bool { return i.Last_data_recv < i.Last_data_sent }

// Silent says that nothing was said on the connection since it was opened, or restored. The two moments that Asked compares
// are both that one then.
func (i *Info) Silent() bool { return i.Data_segs_in == 0 && i.Data_segs_out == 0 }

// Repaired does something with a connection's socket in repair mode, in which the kernel tells and takes what else it keeps
// to itself. Nothing is sent. It leaves other sockets alone and says so. The program must not use the socket meanwhile.
func Repaired(fd int, do func(*unix.TCPInfo) error) (bool, error) {
	info, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
	if err != nil || info.State == closed || info.State == listen {
		return false, nil
	}
	reuse, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR)
	if err != nil {
		return false, err
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR, unix.TCP_REPAIR_ON); err != nil {
		return false, err
	}
	err = do(info)
	if off := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR, unix.TCP_REPAIR_OFF_NO_WP); off != nil {
		return false, off
	}
	// Leaving repair mode clears this.
	unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, reuse)
	return err == nil, err
}

// Look reads what this side knows of a connection. It returns nil for a socket that is none, or one of IPv6.
func Look(fd int) (*Connection, error) {
	here, err := address(unix.Getsockname(fd))
	if err != nil || !here.IsValid() {
		return nil, nil
	}
	there, err := address(unix.Getpeername(fd))
	if err != nil || !there.IsValid() {
		return nil, nil
	}
	c := &Connection{Here: here, There: there}
	is, err := Repaired(fd, func(info *unix.TCPInfo) error {
		var ends [2]uint32
		for i, queue := range []int{toSend, toReceive} {
			if err := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR_QUEUE, queue); err != nil {
				return err
			}
			n, err := unix.GetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_QUEUE_SEQ)
			if err != nil {
				return err
			}
			ends[i] = uint32(n)
		}
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR_QUEUE, noQueue); err != nil {
			return err
		}
		unacked, err := unix.IoctlGetInt(fd, unix.SIOCOUTQ)
		if err != nil {
			return err
		}
		const notSent = 0x894B // SIOCOUTQNSD
		unsent, err := unix.IoctlGetInt(fd, notSent)
		if err != nil {
			return err
		}
		c.Acked, c.Next, c.Expects, c.Unsaid = ends[0]-uint32(unacked), ends[0]-uint32(unsent), ends[1], unacked
		var window struct{ SndWl1, SndWnd, MaxWindow, Takes, Since uint32 } // struct tcp_repair_window
		size := uint32(unsafe.Sizeof(window))
		if _, _, e := unix.Syscall6(unix.SYS_GETSOCKOPT, uintptr(fd), unix.IPPROTO_TCP, unix.TCP_REPAIR_WINDOW, uintptr(unsafe.Pointer(&window)), uintptr(unsafe.Pointer(&size)), 0); e != 0 {
			return e
		}
		c.Window = uint16(min(window.Takes>>((*[8]byte)(unsafe.Pointer(info))[6]>>4), 65535))
		c.Asked, c.Silent = (*Info)(info).Asked(), (*Info)(info).Silent()
		if info.Last_data_recv == info.Last_data_sent { // to the millisecond. An answer that has arrived is confirmed without data
			c.Asked = window.SndWl1 != c.Expects
		}
		c.Quiet = time.Duration(min(info.Last_data_recv, info.Last_data_sent)) * time.Millisecond
		return nil
	})
	if err != nil || !is {
		return nil, err
	}
	return c, nil
}

// address is an IPv4 one, also when it is written as an IPv6 one, or an invalid one.
func address(s unix.Sockaddr, err error) (netip.AddrPort, error) {
	var a netip.AddrPort
	switch s := s.(type) {
	case *unix.SockaddrInet4:
		a = netip.AddrPortFrom(netip.AddrFrom4(s.Addr), uint16(s.Port))
	case *unix.SockaddrInet6:
		a = netip.AddrPortFrom(netip.AddrFrom16(s.Addr).Unmap(), uint16(s.Port))
	}
	if !a.Addr().Is4() {
		return netip.AddrPort{}, err
	}
	return a, err
}

// Same says that nothing was said or heard on it between the two moments, so that either of them can go on.
func (c Connection) Same(o Connection) bool {
	return c.Here == o.Here && c.There == o.There && c.Next == o.Next && c.Expects == o.Expects
}

// Segment is a TCP segment that carries no data, and what a probe needs to be answered.
type Segment struct {
	From, To  netip.AddrPort
	Seq, Ack  uint32
	Flags     byte
	Window    uint16
	Stamped   bool // it has timestamps
	Sent, Saw uint32
	Data      int // the length of what it carried, when it was read from a packet
}

// Parse reads an IPv4 packet that may be cut off after its headers. It says no to anything but TCP.
func Parse(p []byte) (s Segment, ok bool) {
	if len(p) < 20 || p[0]>>4 != 4 || p[9] != unix.IPPROTO_TCP || binary.BigEndian.Uint16(p[6:])&0x1fff != 0 {
		return s, false
	}
	ip, all := int(p[0]&15)*4, int(binary.BigEndian.Uint16(p[2:]))
	if ip < 20 || len(p) < ip+20 {
		return s, false
	}
	t := p[ip:]
	head := int(t[12]>>4) * 4
	if head < 20 || all < ip+head {
		return s, false
	}
	at := func(ip, port []byte) netip.AddrPort {
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(ip)), binary.BigEndian.Uint16(port))
	}
	s = Segment{From: at(p[12:16], t), To: at(p[16:20], t[2:]), Seq: binary.BigEndian.Uint32(t[4:]), Ack: binary.BigEndian.Uint32(t[8:]),
		Flags: t[13], Window: binary.BigEndian.Uint16(t[14:]), Data: all - ip - head}
	for o := t[20:min(head, len(t))]; len(o) > 0 && o[0] != 0; {
		if o[0] == 1 {
			o = o[1:]
			continue
		}
		if len(o) < 2 || o[1] < 2 || int(o[1]) > len(o) {
			break
		}
		if o[0] == 8 && o[1] == 10 {
			s.Stamped, s.Sent, s.Saw = true, binary.BigEndian.Uint32(o[2:]), binary.BigEndian.Uint32(o[6:])
		}
		o = o[o[1]:]
	}
	return s, true
}

// Packet is the segment with its headers. The kernel fills in the length and the checksum of the IP header.
func (s Segment) Packet() []byte {
	p := make([]byte, 40, 52)
	from, to := s.From.Addr().As4(), s.To.Addr().As4()
	p[0], p[8], p[9] = 4<<4|5, 64, unix.IPPROTO_TCP
	copy(p[12:], from[:])
	copy(p[16:], to[:])
	if s.Stamped {
		p = append(p, 1, 1, 8, 10)
		p = binary.BigEndian.AppendUint32(p, s.Sent)
		p = binary.BigEndian.AppendUint32(p, s.Saw)
	}
	t := p[20:]
	binary.BigEndian.PutUint16(t[0:], s.From.Port())
	binary.BigEndian.PutUint16(t[2:], s.To.Port())
	binary.BigEndian.PutUint32(t[4:], s.Seq)
	binary.BigEndian.PutUint32(t[8:], s.Ack)
	t[12], t[13] = byte(len(t)/4<<4), s.Flags
	binary.BigEndian.PutUint16(t[14:], s.Window)
	sum := uint32(unix.IPPROTO_TCP + len(t))
	for _, part := range [][]byte{p[12:20], t} {
		for i := 0; i < len(part); i += 2 {
			sum += uint32(binary.BigEndian.Uint16(part[i:]))
		}
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint16(t[16:], ^uint16(sum))
	return p
}

// Send sends segments from this host's network, whoever they say they are from.
func Send(all ...Segment) error {
	if len(all) == 0 {
		return nil
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_RAW)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var errs []error
	for _, s := range all {
		errs = append(errs, unix.Sendto(fd, s.Packet(), 0, &unix.SockaddrInet4{Addr: s.To.Addr().As4()}))
	}
	return errors.Join(errs...)
}

// Resets end the connection for the other side. It believes a reset only if its number is the very one that it expects next.
// That is one of these two, by whether it has received all that was sent to it.
func (c Connection) Resets() []Segment {
	all := []Segment{{From: c.Here, To: c.There, Seq: c.Next, Ack: c.Expects, Flags: RST | ACK}}
	if c.Acked != c.Next {
		all = append(all, Segment{From: c.Here, To: c.There, Seq: c.Acked, Ack: c.Expects, Flags: RST | ACK})
	}
	return all
}

// Answer is what this side would say to a probe, with which the other makes sure that it is still there. Anything that says
// more than that gets no answer: this side has to hear it itself.
func (c Connection) Answer(probe Segment) (Segment, bool) {
	if probe.From != c.There || probe.To != c.Here || probe.Flags != ACK || probe.Data > 1 || probe.Seq != c.Expects-1 {
		return Segment{}, false
	}
	return Segment{From: c.Here, To: c.There, Seq: c.Next, Ack: c.Expects, Flags: ACK, Window: c.Window, Stamped: probe.Stamped, Sent: probe.Saw, Saw: probe.Sent}, true
}

// Says is whether a segment tells this side anything that it does not know yet, or asks for more than Answer can give. Who
// sends old data again has not heard that it arrived.
func (c Connection) Says(s Segment) bool {
	old := int32(s.Seq+uint32(s.Data)-c.Expects) <= 0 // all that it carries was received before
	probe := s.Data == 0 || s.Data == 1 && s.Seq == c.Expects-1
	return s.Flags&(SYN|FIN|RST) != 0 || !old || !probe || int32(s.Ack-c.Acked) > 0
}
