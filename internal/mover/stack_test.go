package mover

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"transplant/internal/wire"
)

// oneNetwork is a Docker with one network, and one container that may be on it.
type oneNetwork struct {
	sync.Mutex
	id, name, ip string
	labels       map[string]string
	on, runs     bool
	slow         time.Duration // how long Docker takes for a disconnect, before it does it
	forced       chan struct{} // a forced one waits for this
}

func (n *oneNetwork) serve(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		say := func(code int, what any) { w.WriteHeader(code); json.NewEncoder(w).Encode(what) }
		path := r.URL.Path
		var q struct{ Force bool }
		json.NewDecoder(r.Body).Decode(&q)
		n.Lock()
		forced, slow := n.forced, n.slow
		n.Unlock()
		if strings.HasSuffix(path, "/disconnect") {
			if q.Force && forced != nil {
				<-forced
			}
			time.Sleep(slow)
		}
		n.Lock()
		defer n.Unlock()
		networks := map[string]any{}
		if n.on {
			networks["stack_default"] = map[string]any{"IPAddress": n.ip, "NetworkID": "stack_default", "Aliases": []string{"a"}}
		}
		switch {
		case strings.HasSuffix(path, "/disconnect"):
			if !n.on { // as Docker says it
				say(500, map[string]string{"message": "container is not connected to network stack_default"})
				return
			}
			n.on = false
			if !q.Force && n.forced != nil {
				close(n.forced)
				n.forced = nil
			}
		case strings.HasSuffix(path, "/connect"):
			n.on = true
		case strings.HasPrefix(path, "/networks/"):
			in := map[string]any{}
			if n.on {
				in[n.id] = map[string]string{"IPv4Address": n.ip + "/24"}
			}
			say(200, map[string]any{"Id": "0123456789abcdef", "Created": time.Now(), "Containers": in})
		case path == "/containers/json":
			say(200, []any{map[string]any{"Id": n.id, "Names": []string{"/" + n.name}, "Labels": n.labels}})
		case path == "/containers/"+n.id+"/json":
			say(200, map[string]any{"Id": n.id, "Name": "/" + n.name, "Config": map[string]any{"Labels": n.labels}, "State": map[string]any{"Running": n.runs, "Pid": 5, "StartedAt": time.Now()}, "NetworkSettings": map[string]any{"Networks": networks}})
		case strings.HasSuffix(path, "/stop"):
			n.runs = false
			w.WriteHeader(204)
		default:
			say(404, map[string]string{"message": "no"})
		}
	}))
	t.Cleanup(s.Close)
	was := docker
	docker = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", s.Listener.Addr().String())
	}}}
	t.Cleanup(func() { docker = was })
}

func (n *oneNetwork) now() (on, runs bool) { n.Lock(); defer n.Unlock(); return n.on, n.runs }

// twoMoved are two containers of one stack that have both moved. docker compose down and up made both anew on a new network, and the new a
// got the address that b had.
func twoMoved(t *testing.T) (a, b *container, n *oneNetwork) {
	keepsJournalsIn(t)
	somebodyWatches(t)
	n = &oneNetwork{id: strings.Repeat("1", 64), name: "stack-a-1", ip: "198.19.0.3", on: true, runs: true,
		labels: map[string]string{"com.docker.compose.project": "stack", "com.docker.compose.service": "a", "com.docker.compose.container-number": "1"}}
	made := func(id, service, ip string) *container {
		c := &container{ID: strings.Repeat(id, 64), Name: "stack-" + service + "-1", Service: "stack/" + service + "/1"}
		c.Links = []link{{Net: wire.Net{Address: ip + "/24", MAC: "02:00:00:00:00:09"}, Network: "stack_default"}}
		j := &journal{Step: "done", Container: *c}
		if err := errors.Join(os.MkdirAll(c.dir(), 0o700), j.write()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { triedBefore.Delete(c.ID); shutOutAt.Delete(c.ID) })
		return c
	}
	t.Cleanup(func() { outSince.Delete(n.id); runsUntil.Store(0) })
	return made("d", "a", "198.19.0.2"), made("f", "b", "198.19.0.3"), n
}

// Whoever looks after b needs its address. The new a, on the old files, must not get another one for that.
func TestNewCopyOfAnother(t *testing.T) {
	a, b, n := twoMoved(t)
	n.serve(t)
	again, err := b.takeAddress(t.Context(), b.Links[0], t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.keepOut(t.Context(), t.Logf); err != nil { // and somebody looks after a at the same time
		t.Fatal(err)
	}
	again() // b's stand-in has its place
	if on, runs := n.now(); on || !runs {
		t.Errorf("the new a is on the network: %v. It runs, as docker compose waits for it: %v", on, runs)
	}
}

// Both take it off its network in the same moment, and Docker tells one of them that it is not on it. That is no reason to stop it.
func TestBothShutItOut(t *testing.T) {
	a, b, n := twoMoved(t)
	n.forced = make(chan struct{})
	n.serve(t)
	ended := make(chan error)
	go func() { _, err := a.keepOut(t.Context(), t.Logf); ended <- err }()
	time.Sleep(100 * time.Millisecond) // it has seen the new a on the network
	n.Lock()
	n.on = false // the other one was quicker
	close(n.forced)
	n.forced = nil
	n.Unlock()
	if _, err := b.takeAddress(t.Context(), b.Links[0], t.Logf); err != nil {
		t.Error(err)
	}
	if err := <-ended; err != nil {
		t.Error(err)
	}
	if _, runs := n.now(); !runs {
		t.Error("the new a was stopped at once, and docker compose waits for it")
	}
}

// The watcher ends while it takes a neighbour off its network for a moment. Docker does it all the same, perhaps only later.
func TestNeighbourComesBack(t *testing.T) {
	_, b, n := twoMoved(t)
	n.name, n.labels, n.slow = "innocent", nil, 500*time.Millisecond
	n.serve(t)
	ctx, stop := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, stop)
	again, err := b.takeAddress(ctx, b.Links[0], t.Logf)
	if again(); err == nil {
		t.Fatal("this shows nothing")
	}
	for range 2 { // the next watcher looks: before Docker has done it, and after
		if err := online(t.Context(), t.Logf); err != nil {
			t.Error(err)
		}
		time.Sleep(600 * time.Millisecond)
	}
	if on, _ := n.now(); !on {
		t.Error("a container that has nothing to do with it is off its network for good")
	}
}

// docker compose down took one of its two networks away. On the other one all goes on.
func TestOnTheOtherNetwork(t *testing.T) {
	j, _, a := hasMoved(t, "virtax-try")
	mayWait(t)
	newDocker(t, false)
	without(t, "/networks/gone_default")
	c := &j.Container
	c.Links = append(c.Links, link{Net: wire.Net{VNI: 0xeeeeef, Address: "198.20.0.2/24", MAC: "02:00:00:00:00:0a"}, Veth: "vethgone", Bridge: "br-gone", BridgeMTU: 1500, Tunnel: "tpgone", Network: "gone_default"})
	c.Names = map[string][]string{"neighbour": {"198.19.0.9"}} // which has gone since
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	if err := Recover(t.Context(), c.dir(), t.Logf); err != nil {
		t.Error(err)
	}
	if !strings.Contains(a.heard(), "names ") {
		t.Error("the machine is not told that its neighbours have changed")
	}
	j, _ = readJournal(c.dir())
	if err := j.Container.hush(t.Context()); err != nil {
		t.Error("it cannot sleep, go back or leave:", err)
	}
	if who := j.Container.gate(t); who != quiet {
		t.Errorf("the gate says %q", who)
	}
}

// Its network was made again, so its neighbours have other hardware addresses, even if they have the same names and addresses as before. Its
// machine is told once.
func TestNeighboursUnderTheSameAddresses(t *testing.T) {
	j, _, a := hasMoved(t, "virtax-try")
	newDocker(t, false)
	c, err := &j.Container, error(nil)
	if c.Names, err = c.neighbours(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Recover(t.Context(), c.dir(), t.Logf); err != nil {
			t.Error(err)
		}
	}
	if n := strings.Count(a.heard(), "names "); n != 1 {
		t.Errorf("the machine is told of it %d times", n)
	}
}

// without lets Docker know nothing of some things any more.
func without(t *testing.T, paths ...string) {
	real := docker.Transport
	docker.Transport = sends(func(r *http.Request) (*http.Response, error) {
		if r.Method == "DELETE" || slices.ContainsFunc(paths, func(p string) bool { return strings.HasPrefix(r.URL.Path, p) }) {
			return &http.Response{StatusCode: 404, Status: "404 Not Found", Header: http.Header{}, Body: http.NoBody, Request: r}, nil
		}
		return real.RoundTrip(r)
	})
}

// The clients have changed over to the container's own address. Then somebody takes the old stack down with its network, perhaps restarts
// this host as well, and wants to be rid of what is left here.
func TestLeaveAfterDown(t *testing.T) {
	for _, after := range []string{"nothing", "down", "down and a restart"} {
		j, v, a := hasMoved(t, "virtax-try")
		mayWait(t)
		newDocker(t, false)
		without(t)
		a.says["clients"] = wire.Clients{}
		c := &j.Container
		if err := Recover(t.Context(), c.dir(), t.Logf); err != nil {
			t.Fatal(err)
		}
		there := v.there()
		there["port"] = []thing{{ID: "prt_1", Address: "203.0.113.1", Port: 5432, Labels: map[string]string{"transplant-open": c.short(), leadsTo: "5432"}}}
		v.keep(there)
		if after != "nothing" {
			without(t, "/networks/")
			if out, err := exec.Command("ip", "link", "del", "br-tried").CombinedOutput(); err != nil {
				t.Fatal(err, string(out))
			}
			if after != "down" {
				if err := nft(t.Context(), c.noTables()); err != nil {
					t.Fatal(err)
				}
			}
			t.Log("the watcher meanwhile:", Recover(t.Context(), c.dir(), t.Logf))
		}
		if err := Leave(t.Context(), "tried", true, 0, t.Logf); err != nil {
			t.Errorf("after %s: %v", after, err)
		}
		if len(Journals()) > 0 {
			t.Errorf("after %s this host still has something of it", after)
		}
	}
}

// Its port was published at an address that this host does not have now, such as that of a VPN. The stand-in stays as it is.
func TestPortAtAnAddressThatIsGone(t *testing.T) {
	c, e := placed("net_a"), &fakeEngine{portTaken: true}
	e.serve(t, c)
	defer triedBefore.Delete(c.ID)
	c.Opened = map[string][]binding{"5432/tcp": {{HostIp: "192.0.2.77", HostPort: "5432"}}}
	for range 3 {
		c.guardPlace(t.Context(), t.Logf)
		triedBefore.Delete(c.ID)
	}
	if e.tried != 1 || !e.there {
		t.Errorf("the stand-in was made %d times. It is there: %v", e.tried, e.there)
	}
}

// docker compose run db pg_dump makes a container for the same service, but not in its place.
func TestOneOff(t *testing.T) {
	labels := map[string]string{"com.docker.compose.project": "stack", "com.docker.compose.service": "db", "com.docker.compose.container-number": "1"}
	c := &container{ID: "c", Service: service(labels)}
	if !c.replacedBy("another", nil, labels, nil) {
		t.Error("this shows nothing")
	}
	labels["com.docker.compose.oneoff"] = "True"
	if c.replacedBy("another", nil, labels, nil) {
		t.Error("it is taken for one in its place, and stopped")
	}
}
