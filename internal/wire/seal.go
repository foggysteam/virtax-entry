package wire

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Between two servers, what the mover and the agent say to each other is encrypted: it is the memory of a program. Both make
// the same key from the token, which came to the machine through virtax. So nobody without it can read along, or pass for
// either of them.
func sealed(token string) (*tls.Config, error) {
	seed := sha256.Sum256([]byte("transplant's key from the token " + token))
	key := ed25519.NewKeyFromSeed(seed[:])
	template := x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().AddDate(100, 0, 0)}
	cert, err := x509.CreateCertificate(rand.Reader, &template, &template, key.Public(), key)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:                  tls.VersionTLS13,
		Certificates:                []tls.Certificate{{Certificate: [][]byte{cert}, PrivateKey: key}},
		ClientAuth:                  tls.RequireAnyClientCert,
		InsecureSkipVerify:          true, // of names and authorities, of which there are none here. The key is what counts:
		DynamicRecordSizingDisabled: true,
		VerifyConnection: func(s tls.ConnectionState) error {
			if theirs, ok := s.PeerCertificates[0].PublicKey.(ed25519.PublicKey); !ok || !theirs.Equal(key.Public()) {
				return errors.New("the other side does not have the token")
			}
			return nil
		},
	}, nil
}

// unwrap gives a sealed connection the shape of an ordinary one, because CRIU has to be able to use it: the near end of a
// connection within this host, whose far end is relayed.
func unwrap(t *tls.Conn) (*net.TCPConn, error) {
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	defer l.Close()
	near, err := net.DialTCP("tcp4", nil, l.Addr().(*net.TCPAddr))
	if err != nil {
		return nil, err
	}
	for {
		far, err := l.AcceptTCP()
		if err != nil {
			near.Close()
			return nil, err
		}
		if far.RemoteAddr().String() != near.LocalAddr().String() {
			far.Close() // somebody else on this host was quicker
			continue
		}
		go relay(far, t)
		return near, nil
	}
}

type half interface {
	net.Conn
	CloseWrite() error
}

func relay(a, b half) {
	var both sync.WaitGroup
	for _, way := range [][2]half{{a, b}, {b, a}} {
		both.Go(func() {
			from, to := way[0], way[1]
			buf := make([]byte, 256<<10)
			_, err := io.CopyBuffer(struct{ io.Writer }{to}, struct{ io.Reader }{from}, buf)
			if err != nil { // broken, and not ended: both sides have to hear of it at once
				a.Close()
				b.Close()
				return
			}
			to.CloseWrite()
		})
	}
	both.Wait()
	a.Close()
	b.Close()
}

// Accept is the agent's side. A connection from the machine's own host comes as it is, and any other sealed. Which one it is
// shows in its first byte: a TLS handshake begins with 22, and a request with its length, which is never that large.
func Accept(conn *net.TCPConn, token string) (*net.TCPConn, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	first, n := make([]byte, 1), 0
	if rerr := raw.Read(func(fd uintptr) bool {
		n, _, err = unix.Recvfrom(int(fd), first, unix.MSG_PEEK)
		return err != unix.EAGAIN
	}); rerr != nil {
		return nil, rerr
	}
	if err != nil || n == 0 || first[0] != 22 {
		return conn, err
	}
	config, err := sealed(token)
	if err != nil {
		return nil, err
	}
	t := tls.Server(conn, config)
	if err := t.Handshake(); err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return unwrap(t)
}
