package mover

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// neighbour is another container on the bridge: a veth pair, of which the test has the container's end.
type neighbour struct {
	fd, index int
	mac       net.HardwareAddr
}

func newNeighbour(t *testing.T) *neighbour {
	ctx := context.Background()
	if _, err := run.In(ctx, "link add web0 type veth peer name web1\nlink set web0 master br-tried up\nlink set web1 address 02:00:00:00:00:33 up\n", "ip", "-batch", "-"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { run.Out(ctx, "ip", "link", "del", "web0") })
	fd := hears(t, "web1")
	i, err := net.InterfaceByName("web1")
	if err != nil {
		t.Fatal(err)
	}
	return &neighbour{fd, i.Index, i.HardwareAddr}
}

// hears is a socket with all that a device sends or gets from now on.
func hears(t *testing.T, device string) int {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_NONBLOCK, int(ntohs(unix.ETH_P_ALL)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	i, err := net.InterfaceByName(device)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: ntohs(unix.ETH_P_ALL), Ifindex: i.Index}); err != nil {
		t.Fatal(err)
	}
	return fd
}

// asks says who answers to an address, if it asks everybody or the one that it knew.
func (n *neighbour) asks(ip string, to net.HardwareAddr) net.HardwareAddr {
	q := append(append(append([]byte{}, to...), n.mac...), 8, 6, 0, 1, 8, 0, 6, 4, 0, 1)
	q = append(append(q, n.mac...), 198, 19, 0, 3, 0, 0, 0, 0, 0, 0)
	q = append(q, net.ParseIP(ip).To4()...)
	for range 3 {
		unix.Sendto(n.fd, q, 0, &unix.SockaddrLinklayer{Ifindex: n.index})
		for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			buf := make([]byte, 2000)
			if got, _, err := unix.Recvfrom(n.fd, buf, 0); err == nil && got >= 42 && buf[12] == 8 && buf[13] == 6 && buf[21] == 2 && net.IP(buf[28:32]).String() == ip && bytes.Equal(buf[:6], n.mac) {
				return net.HardwareAddr(bytes.Clone(buf[22:28]))
			}
		}
	}
	return nil
}

// connects sends the first packet of a connection.
func (n *neighbour) connects(ip string, to net.HardwareAddr) {
	p := []byte{0x45, 0, 0, 40, 0, 1, 0x40, 0, 64, 6, 0, 0, 198, 19, 0, 3}
	p = append(p, net.ParseIP(ip).To4()...)
	sum := uint32(0)
	for i := 0; i < 20; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(p[i:]))
	}
	binary.BigEndian.PutUint16(p[10:], ^uint16(sum+sum>>16))
	p = append(p, 0x9c, 0x40, 0x15, 0x38, 0, 0, 0, 1, 0, 0, 0, 0, 0x50, 2, 0xff, 0xff, 0, 0, 0, 0)
	unix.Sendto(n.fd, append(append(append(append([]byte{}, to...), n.mac...), 8, 0), p...), 0, &unix.SockaddrLinklayer{Ifindex: n.index})
	time.Sleep(200 * time.Millisecond)
}

// A neighbour that has just started knows no hardware address. It has to find the container that sleeps, or it could not wake it.
func TestNewNeighbourOfASleeper(t *testing.T) {
	everybody := net.HardwareAddr{255, 255, 255, 255, 255, 255}
	// Where Docker runs, it lets nothing pass but what it has a rule for, as for each bridge of its own.
	rule := strings.Fields("FORWARD -i br-tried -o br-tried -j ACCEPT")
	if _, err := run.Out(t.Context(), "iptables", append([]string{"-I"}, rule...)...); err == nil {
		defer run.Out(context.Background(), "iptables", append([]string{"-D"}, rule...)...)
	}
	for _, restarted := range []bool{false, true} {
		j, v, _ := hasMoved(t, "other-try")
		mayWait(t)
		newDocker(t, false)
		somebodyWatches(t)
		ctx, c := t.Context(), &j.Container
		if !restarted {
			if err := Recover(ctx, c.dir(), t.Logf); err != nil {
				t.Fatal(err)
			}
			if err := c.hush(ctx); err != nil {
				t.Fatal(err)
			}
			j, _ = readJournal(c.dir())
			c = &j.Container
		}
		v.keep(map[string][]thing{"machine": {{ID: "mch_1", Phase: "hibernated", Labels: map[string]string{"transplant": "themark"}}}})
		j.Asleep = &asleep{Since: time.Now()}
		if err := j.write(); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := Recover(ctx, c.dir(), t.Logf); err != nil {
				t.Fatal(err)
			}
		}
		if who := c.gate(t); who != quiet || strings.Contains(v.asked(), "machine wake") {
			t.Fatalf("the gate says %q, and it is awake: %v", who, strings.Contains(v.asked(), "machine wake"))
		}
		watched, stop := context.WithCancel(ctx)
		ended := make(chan error)
		w := watcher{dir: c.dir(), say: t.Logf}
		go func() { ended <- w.night(watched, j) }()
		time.Sleep(50 * time.Millisecond)
		web := newNeighbour(t)
		own, _ := net.ParseMAC(c.Links[0].MAC)
		if at := web.asks("198.19.0.2", everybody); at.String() != own.String() {
			t.Errorf("restarted %v: a new neighbour hears that it is at %q", restarted, at)
		}
		if _, err := run.Out(ctx, "nft", "list", "table", "bridge", c.table()); err != nil {
			t.Log("this kernel has no firewall for bridges, so who makes sure of an address is not tried:", err)
		} else if at := web.asks("198.19.0.2", own); at.String() != own.String() {
			t.Errorf("restarted %v: one that makes sure hears that it is at %q", restarted, at)
		}
		if at := web.asks("198.19.0.77", everybody); at != nil {
			t.Errorf("restarted %v: %s answers for an address that nobody has", restarted, at)
		}
		if !restarted { // the network is made again under another name, and the journal says so
			for _, bridge := range []string{"br-other", "br-tried"} {
				now, _ := readJournal(c.dir())
				now.Container.Links[0].Bridge = bridge
				if err := now.write(); err != nil {
					t.Fatal(err)
				}
				if at := web.asks("198.19.0.2", everybody); (at == nil) != (bridge == "br-other") {
					t.Errorf("its network is on %s, and on br-tried a neighbour hears that it is at %q", bridge, at)
				}
			}
		}
		if c.waitedFor(ctx) {
			t.Errorf("restarted %v: it would be woken for a question about its hardware address", restarted)
		}
		web.connects("198.19.0.2", own)
		for began := time.Now(); !strings.Contains(v.asked(), "machine wake"); time.Sleep(20 * time.Millisecond) {
			if time.Since(began) > 10*time.Second {
				t.Errorf("restarted %v: a neighbour connects, and nobody wakes it", restarted)
				break
			}
		}
		stop()
		t.Log("the night ended:", <-ended) // there is no machine here that could wake up
		run.Out(ctx, "ip", "link", "del", "web0")
	}
}

// This host has restarted, and virtax comes up after Docker. A container that speaks first is heard only once somebody has knocked.
func TestKnocksAgain(t *testing.T) {
	j, _, _ := hasMoved(t, "other-try")
	newDocker(t, false)
	ctx, c := t.Context(), &j.Container
	if err := Recover(ctx, c.dir(), t.Logf); err != nil {
		t.Fatal(err)
	}
	if _, err := run.In(ctx, "link add virtax-try type dummy\nlink set virtax-try up\nroute add 198.18.0.2/32 dev virtax-try src 198.18.0.1\nneigh replace 198.18.0.2 lladdr 02:00:00:00:00:07 dev virtax-try nud permanent\n", "ip", "-batch", "-"); err != nil {
		t.Fatal(err)
	}
	defer run.Out(context.Background(), "ip", "link", "del", "virtax-try")
	time.Sleep(50 * time.Millisecond)
	fd := hears(t, "virtax-try")
	if err := Recover(ctx, c.dir(), t.Logf); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	const inside = 14 + 20 + 8 + 8 + 12 // where the tunnel's packet says what it brings. The device sends others of its own
	knocks, asks := 0, 0
	bridge, _ := net.InterfaceByName("br-tried")
	question := append(append([]byte{0, 1, 8, 0, 6, 4, 0, 1}, bridge.HardwareAddr...), 198, 19, 0, 1, 0, 0, 0, 0, 0, 0, 198, 19, 0, 2)
	for buf := make([]byte, 2000); ; {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			break
		} else if n > inside+2 && buf[inside] == 0x88 && buf[inside+1] == 0xb5 {
			knocks++
		} else if n > inside+2 && buf[inside] == 8 && buf[inside+1] == 6 && bytes.HasPrefix(buf[inside+2:n], question) {
			asks++
		}
	}
	if knocks == 0 {
		t.Error("virtax has a way to the machine now, and nobody knocks")
	}
	if asks == 0 {
		t.Error("the container does not learn the hardware address of the bridge")
	}
}

// docker compose down took one of its two networks away, and this host has restarted. On the other one it is still led to.
func TestOneOfTwoNetworks(t *testing.T) {
	j, _, _ := hasMoved(t, "virtax-try")
	newDocker(t, false)
	real := docker.Transport
	docker.Transport = sends(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/networks/gone_default" {
			return &http.Response{StatusCode: 404, Status: "404 Not Found", Header: http.Header{}, Body: http.NoBody, Request: r}, nil
		}
		return real.RoundTrip(r)
	})
	c := &j.Container
	gone := link{Net: wire.Net{VNI: 0xeeeeef, Address: "198.20.0.2/24", MAC: "02:00:00:00:00:0a"}, Veth: "vethgone", Bridge: "br-gone", BridgeMTU: 1500, Tunnel: "tpgone", Network: "gone_default"}
	c.Links = append([]link{gone}, c.Links...)
	defer run.Out(context.Background(), "ip", "link", "del", "tpgone")
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	Recover(t.Context(), c.dir(), t.Logf)
	if who := c.gate(t); who != moved {
		t.Errorf("the gate says %q", who)
	}
	if _, err := os.Stat("/sys/class/net/br-tried/brif/tptried"); err != nil {
		t.Error(err)
	}
}

type sends func(*http.Request) (*http.Response, error)

func (s sends) RoundTrip(r *http.Request) (*http.Response, error) { return s(r) }

// fakeEngine answers as Docker does for the place of one container on its networks.
type fakeEngine struct {
	sync.Mutex
	portTaken    bool
	there, ports bool // the stand-in, and whether it has the ports
	tried        int  // how often it asked for them
	created      time.Time
	gone         string // a network
	neighbour    string // its address on net_a
	off          int    // how often it was taken off
}

func (e *fakeEngine) serve(t *testing.T, c *container) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.Lock()
		defer e.Unlock()
		say := func(code int, what any) {
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(what)
		}
		path, none, networks := r.URL.Path, map[string]string{"message": "no"}, map[string]any{}
		for _, l := range c.Links {
			networks[l.Network] = map[string]any{"IPAddress": l.ip(), "NetworkID": l.Network}
		}
		switch {
		case strings.HasPrefix(path, "/images/"):
			say(200, none)
		case path == "/containers/create":
			var q struct {
				HostConfig struct{ PortBindings map[string][]binding }
			}
			json.NewDecoder(r.Body).Decode(&q)
			if e.ports = len(q.HostConfig.PortBindings) > 0; e.ports {
				e.tried++
			}
			say(201, map[string]string{"Id": "standin"})
		case path == "/containers/standin/start":
			if e.ports && e.portTaken {
				say(500, map[string]string{"message": "port is already allocated"})
				return
			}
			e.there = true
			w.WriteHeader(204)
		case path == "/containers/"+c.standInName()+"/json", path == "/containers/standin/json":
			if !e.there {
				say(404, none)
				return
			}
			ports := map[string]any{}
			if e.ports {
				ports["5432/tcp"] = []binding{{HostPort: "5432"}}
			}
			say(200, map[string]any{"Id": "standin", "State": map[string]any{"Running": true}, "HostConfig": map[string]any{"PortBindings": ports}, "NetworkSettings": map[string]any{"Networks": networks}})
		case path == "/containers/"+strings.Repeat("a", 64)+"/json":
			say(200, map[string]any{"Id": strings.Repeat("a", 64), "Name": "/innocent", "State": map[string]any{"Running": true}, "NetworkSettings": map[string]any{"Networks": map[string]any{"net_a": map[string]any{"IPAddress": e.neighbour, "NetworkID": "net_a"}}}})
		case r.Method == "DELETE":
			e.there = false
			w.WriteHeader(204)
		case strings.HasSuffix(path, "/disconnect"):
			e.off++
		case strings.HasPrefix(path, "/networks/"):
			if filepath.Base(path) == e.gone {
				say(404, none)
				return
			}
			all := map[string]any{}
			if e.neighbour != "" {
				all[strings.Repeat("a", 64)] = map[string]string{"IPv4Address": e.neighbour + "/24"}
			}
			say(200, map[string]any{"Id": "0123456789abcdef", "Created": e.created, "Containers": all})
		default:
			say(500, none)
		}
	}))
	t.Cleanup(s.Close)
	was := docker
	docker = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", s.Listener.Addr().String())
	}}}
	t.Cleanup(func() { docker = was })
}

func placed(networks ...string) *container {
	c := &container{ID: strings.Repeat("d", 64), Name: "tried", Service: "tried/db/1", Opened: map[string][]binding{"5432/tcp": {{HostPort: "5432"}}}}
	for _, n := range networks {
		c.Links = append(c.Links, link{Net: wire.Net{Address: "198.19.0.2/24", MAC: "02:00:00:00:00:09"}, Network: n})
	}
	return c
}

// Somebody has its port when the stand-in is made, and gives it back later.
func TestPortsOpenLater(t *testing.T) {
	c, e := placed("net_a"), &fakeEngine{portTaken: true}
	e.serve(t, c)
	somebody, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer somebody.Close()
	_, port, _ := net.SplitHostPort(somebody.Addr().String())
	c.Opened = map[string][]binding{"5432/tcp": {{HostIp: "127.0.0.1", HostPort: port}}}
	if err := c.guardPlace(t.Context(), t.Logf); err == nil || !e.there {
		t.Errorf("the stand-in is there: %v. %v", e.there, err)
	}
	if c.guardPlace(t.Context(), t.Logf); e.tried != 1 {
		t.Error("it tries again at each look")
	}
	triedBefore.Delete(c.ID) // some time later
	if err := c.guardPlace(t.Context(), t.Logf); err == nil || !e.there || e.tried != 1 {
		t.Errorf("a stand-in that works was made again for a port that is still taken: %d. %v", e.tried, err)
	}
	e.portTaken = false
	somebody.Close()
	triedBefore.Delete(c.ID)
	if err := c.guardPlace(t.Context(), t.Logf); err != nil || !e.there || !e.ports {
		t.Errorf("the port is free, and the stand-in has it: %v. %v", e.ports, err)
	}
}

// docker compose has just made the network again. It is about to start a new container with the same port, and must not fail.
func TestPortsWaitForCompose(t *testing.T) {
	keepsJournalsIn(t)
	somebodyWatches(t)
	c, e := placed("net_a"), &fakeEngine{created: time.Now()}
	e.serve(t, c)
	defer shutOutAt.Delete(c.ID)
	for range 2 {
		if err := c.guardPlace(t.Context(), t.Logf); err != nil || !e.there || e.ports {
			t.Errorf("the stand-in is there: %v, and has the port: %v. %v", e.there, e.ports, err)
		}
	}
	shutOutAt.Store(c.ID, time.Now()) // it came
	if err := c.guardPlace(t.Context(), t.Logf); err != nil || !e.ports {
		t.Errorf("it has the port: %v. %v", e.ports, err)
	}
	shutOutAt.Delete(c.ID)
	e.ports, e.created = false, time.Now().Add(-31*time.Second) // or did not come
	if err := c.guardPlace(t.Context(), t.Logf); err != nil || !e.ports {
		t.Errorf("it has the port: %v. %v", e.ports, err)
	}
}

// docker compose down took one of its networks away, and on the other one somebody has its address, who is not to be disturbed for nothing.
func TestNobodyIsTakenOffForNothing(t *testing.T) {
	keepsJournalsIn(t)
	c, e := placed("net_a", "net_b"), &fakeEngine{gone: "net_b", neighbour: "198.19.0.2"}
	e.serve(t, c)
	if err := c.guardPlace(t.Context(), t.Logf); err == nil || e.off > 0 {
		t.Errorf("it was taken off its network %d times. %v", e.off, err)
	}
}

// Docker takes a question and does not answer. The way to a container that has moved needs nothing of Docker.
func TestDockerHangs(t *testing.T) {
	j, _, _ := hasMoved(t, "virtax-try")
	newDocker(t, false)
	ctx, c := t.Context(), &j.Container
	if err := Recover(ctx, c.dir(), t.Logf); err != nil {
		t.Fatal(err)
	}
	docker.Transport = sends(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	if err := nft(ctx, c.noTables()); err != nil { // somebody loads the firewall anew
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { Recover(ctx, c.dir(), t.Logf); close(ended) }()
	select {
	case <-ended:
	case <-time.After(40 * time.Second):
		t.Fatal("it hangs")
	}
	if who := c.gate(t); who != moved {
		t.Errorf("the gate says %q", who)
	}
}
