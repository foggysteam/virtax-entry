package land

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"transplant/internal/run"
)

// On a network that a user made, Docker itself answers a container's questions about names, at this address within the
// container. The agent takes that over: the old host tells it who is on the same networks, whenever that changes. About all
// others it asks the machine's own name servers.
const nameServer = "127.0.0.11:53"

const (
	typeA    = 1
	typeAAAA = 28
)

func (a *agent) answerNames() error {
	if a.state.Names == nil || a.names != nil {
		return nil
	}
	return inside(func() error {
		packets, err := net.ListenPacket("udp4", nameServer)
		if err != nil {
			return err
		}
		streams, err := net.Listen("tcp4", nameServer)
		if err != nil {
			packets.Close()
			return err
		}
		a.names = []io.Closer{packets, streams}
		a.known.Store(&a.state.Names)
		go func() {
			for {
				buf := make([]byte, 4096)
				n, from, err := packets.ReadFrom(buf)
				if errors.Is(err, net.ErrClosed) {
					return
				}
				if err != nil {
					continue
				}
				go func() {
					if reply := answer(*a.known.Load(), buf[:n], "udp4"); reply != nil {
						packets.WriteTo(reply, from)
					}
				}()
			}
		}()
		go func() {
			for {
				conn, err := streams.Accept()
				if err != nil {
					return
				}
				go func() {
					defer conn.Close()
					for {
						conn.SetDeadline(time.Now().Add(10 * time.Second))
						q, err := readLong(conn)
						if err != nil {
							return
						}
						reply := answer(*a.known.Load(), q, "tcp4")
						if reply == nil || writeLong(conn, reply) != nil {
							return
						}
					}
				}()
			}
		}()
		return nil
	})
}

// rename is told who the container's neighbours are now. One of them may be another container at the same address.
func (a *agent) rename(ctx context.Context, names map[string][]string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil || a.state.Names == nil {
		return errors.New("no container here asks for names")
	}
	a.state.Names = names
	a.known.Store(&names)
	run.Out(ctx, "ip", "-n", netns, "neigh", "flush", "all") // or it goes on looking for them where they were, for up to a minute
	return a.save()
}

// answer gives the reply to one question, or nothing if nobody has one.
func answer(known map[string][]string, q []byte, network string) []byte {
	name, kind, end := question(q)
	addresses, ours := known[name]
	if !ours {
		return ask(q, network)
	}
	// The same header with "this is a reply" and "recursion is available" set, the question, and one record for each address.
	reply := append([]byte(nil), q[:end]...)
	reply[2] = reply[2]&0x01 | 0x80
	reply[3] = 0x80
	clear(reply[6:12])
	if kind != typeA {
		return reply // the name exists, and has nothing of this kind
	}
	for _, text := range addresses {
		ip := net.ParseIP(text).To4()
		if ip == nil {
			continue
		}
		reply = append(reply, 0xc0, 12, 0, typeA, 0, 1, 0, 0, 0, 10, 0, 4) // the name at offset 12, for 10 seconds
		reply = append(reply, ip...)
		reply[7]++
	}
	return reply
}

// question reads the only question of a query. Anything unusual comes back without a name, and goes to a real name server.
func question(q []byte) (name string, kind uint16, end int) {
	if len(q) < 12 || q[2]&0xf8 != 0 || binary.BigEndian.Uint16(q[4:]) != 1 {
		return "", 0, 0
	}
	var labels []string
	at := 12
	for at < len(q) && q[at] != 0 {
		size := int(q[at])
		if size > 63 || at+1+size > len(q) {
			return "", 0, 0
		}
		labels = append(labels, string(q[at+1:at+1+size]))
		at += 1 + size
	}
	if at+5 > len(q) || binary.BigEndian.Uint16(q[at+3:]) != 1 {
		return "", 0, 0
	}
	return strings.ToLower(strings.Join(labels, ".")), binary.BigEndian.Uint16(q[at+1:]), at + 5
}

// ask passes a question on to the machine's name servers, one after the other.
func ask(q []byte, network string) []byte {
	if len(q) < 12 {
		return nil
	}
	raw, _ := os.ReadFile("/etc/resolv.conf")
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "nameserver" {
			continue
		}
		if reply, err := askOne(q, network, net.JoinHostPort(f[1], "53")); err == nil {
			return reply
		}
	}
	reply := append([]byte(nil), q...)
	reply[2], reply[3] = reply[2]&0x01|0x80, 0x82 // the server failed
	return reply
}

func askOne(q []byte, network, server string) ([]byte, error) {
	conn, err := net.DialTimeout(network[:3], server, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	if network == "tcp4" {
		if err := writeLong(conn, q); err != nil {
			return nil, err
		}
		return readLong(conn)
	}
	if _, err := conn.Write(q); err != nil {
		return nil, err
	}
	buf := make([]byte, 64<<10)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		if n >= 12 && buf[0] == q[0] && buf[1] == q[1] {
			return buf[:n], nil
		}
	}
}

// Over TCP, a message comes after its length.
func readLong(r io.Reader) ([]byte, error) {
	var size [2]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	m := make([]byte, binary.BigEndian.Uint16(size[:]))
	_, err := io.ReadFull(r, m)
	return m, err
}

func writeLong(w io.Writer, m []byte) error {
	if len(m) > 0xffff {
		return fmt.Errorf("a DNS message of %d bytes", len(m))
	}
	_, err := w.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(m))), m...))
	return err
}
