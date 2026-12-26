package mover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"transplant/internal/run"
)

// opened is a port of this host that Docker led to the container (docker run -p). Docker's rules for that stay in place after
// a move, until this host restarts. Then the container is one that does not run, for Docker, and its ports are closed. So
// this program opens them again.
type opened struct{ Protocol, At, HostPort, Port string }

// local says that a port is open to this host itself by way of 127.0.0.1, which the kernel does not lead anywhere else.
func (o opened) local() bool {
	ip := net.ParseIP(o.At)
	return o.Protocol == "tcp" && (ip == nil || ip.IsUnspecified() || ip.IsLoopback())
}

func (c *container) publish(ctx context.Context) error {
	if len(c.Links) == 0 || len(c.Opened) == 0 {
		return nil
	}
	script := fmt.Sprintf("add chain inet %[1]s opened { type nat hook prerouting priority -101; }\nadd chain inet %[1]s opened_here { type nat hook output priority -101; }\n", c.table())
	for _, o := range c.Opened {
		at := "fib daddr type local ip daddr != 127.0.0.0/8"
		if ip := net.ParseIP(o.At); ip != nil && ip.IsLoopback() {
			continue
		} else if ip != nil && !ip.IsUnspecified() {
			at = "ip daddr " + o.At
		}
		for _, chain := range []string{"opened", "opened_here"} {
			script += fmt.Sprintf("add rule inet %s %s %s %s dport %s dnat ip to %s:%s\n", c.table(), chain, at, o.Protocol, o.HostPort, c.Links[0].ip(), o.Port)
		}
	}
	if err := nft(ctx, script); err != nil {
		return err
	}
	c.unpublish(ctx)
	var errs []error
	for _, o := range c.Opened {
		// Docker lets nothing through to a container that does not run. This chain is the one that it leaves to others.
		_, err := run.Out(ctx, "iptables", append([]string{"-I"}, c.letThrough(o)...)...)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (c *container) published(ctx context.Context) bool {
	_, err := run.Out(ctx, "nft", "list", "chain", "inet", c.table(), "opened")
	return err == nil || len(c.Links) == 0 || len(c.Opened) == 0
}

func (c *container) letThrough(o opened) []string {
	return strings.Fields(fmt.Sprintf("DOCKER-USER -d %s -p %s --dport %s -j ACCEPT", c.Links[0].ip(), o.Protocol, o.Port))
}

// unpublish takes out of Docker's chain what publish put there. The rest goes with the gate.
func (c *container) unpublish(ctx context.Context) {
	for _, o := range c.Opened {
		for len(c.Links) > 0 {
			if _, err := run.Out(ctx, "iptables", append([]string{"-D"}, c.letThrough(o)...)...); err != nil {
				break
			}
		}
	}
}

// proxy leads 127.0.0.1 to the container, as Docker's own proxy does. It stops when ctx ends. Where Docker still does it, the
// port is taken, and there is nothing to do.
func (c *container) proxy(ctx context.Context) {
	for _, o := range c.Opened {
		if !o.local() || len(c.Links) == 0 {
			continue
		}
		l, err := net.Listen("tcp4", "127.0.0.1:"+o.HostPort)
		if err != nil {
			continue
		}
		context.AfterFunc(ctx, func() { l.Close() })
		go func() {
			for {
				from, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					to, err := net.Dial("tcp4", c.Links[0].ip()+":"+o.Port)
					if err != nil {
						from.Close()
						return
					}
					go both(from, to)
					both(to, from)
				}()
			}
		}()
	}
}

func both(to, from net.Conn) {
	io.Copy(to, from)
	if t, ok := to.(*net.TCPConn); ok {
		t.CloseWrite()
	}
}
