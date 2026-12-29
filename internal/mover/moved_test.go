package mover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// fakeDocker takes the place of the Docker engine. It has one network and the old copy, which may run again.
type fakeDocker struct {
	sync.Mutex
	runs   bool
	off    bool              // its network
	began  time.Time         // when it started
	labels map[string]string // those of docker compose
	events chan struct{}
}

func (d *fakeDocker) start() {
	d.Lock()
	d.runs = true
	d.Unlock()
	d.events <- struct{}{}
}

func (d *fakeDocker) running() bool { d.Lock(); defer d.Unlock(); return d.runs }

func newDocker(t *testing.T, runs bool) *fakeDocker {
	d := &fakeDocker{runs: runs, events: make(chan struct{})}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events" {
			for w.(http.Flusher).Flush(); ; w.(http.Flusher).Flush() {
				select {
				case <-d.events:
					w.Write([]byte("{\"Type\":\"container\",\"Action\":\"start\"}\n"))
				case <-r.Context().Done():
					return
				}
			}
		}
		d.Lock()
		defer d.Unlock()
		switch path := r.URL.Path; {
		case strings.HasSuffix(path, "/disconnect"):
			d.off = true
		case strings.HasPrefix(path, "/networks/"):
			w.Write([]byte(`{"Id":"0123456789abcdef","Options":{"com.docker.network.bridge.name":"br-tried"},"IPAM":{"Config":[{"Subnet":"198.19.0.0/24"}]}}`))
		case strings.HasSuffix(path, "/stop"):
			d.runs = false
			w.WriteHeader(204)
		case strings.HasSuffix(path, "/start"):
			d.runs = true
			w.WriteHeader(204)
		case strings.HasPrefix(path, "/containers/eee"):
			networks := map[string]any{"tried_default": map[string]any{}}
			if d.off {
				networks = nil
			}
			json.NewEncoder(w).Encode(map[string]any{"Id": strings.Repeat("e", 64), "Name": "/tried", "Config": map[string]any{"Labels": d.labels}, "NetworkSettings": map[string]any{"Networks": networks},
				"State": map[string]any{"Running": d.runs, "Pid": 4242, "StartedAt": d.began}})
		case path == "/containers/json":
			w.Write([]byte("[]"))
		default:
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(s.Close)
	was := docker
	docker = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", s.Listener.Addr().String())
	}}}
	t.Cleanup(func() { docker = was })
	return d
}

func fromPoint(id string) thing {
	return thing{ID: id, Name: id, Disks: []struct{ Name, Disk string }{{"boot", "dsk_" + id}}}
}

// hasMoved is a container that has moved, on a host that has restarted since. The network is there, and device leads to the machine.
func hasMoved(t *testing.T, device string) (*journal, fakeVirtax, *fakeAgent) {
	if _, err := exec.LookPath("nft"); err != nil || os.Getuid() != 0 {
		t.Skip("needs nft and root")
	}
	ctx := context.Background()
	const mark = "themark"
	a := newAgent(t)
	a.says["status"] = wire.Status{Move: mark, Running: true, Released: true}
	j := &journal{Boot: "the one before", Step: "done", Machine: machine{ID: "mch_1", Name: "tried-1", Address: "198.18.0.2", Host: "198.18.0.1", Tunnel: "198.18.0.2:4789", Agent: a.at, Token: a.token, Mark: mark}}
	c := &j.Container
	c.ID, c.Name, c.PID = strings.Repeat("e", 64), "tried", 77
	c.Links = []link{{Net: wire.Net{VNI: 0xeeeeee, Address: "198.19.0.2/24", MAC: "02:00:00:00:00:09"}, Veth: "vethtried", Bridge: "br-tried", BridgeMTU: 1500, Tunnel: "tptried", Network: "tried_default"}}
	clear := func() {
		for _, l := range []string{device, "tptried", "br-tried"} {
			run.Out(ctx, "ip", "link", "del", l)
		}
		nft(ctx, c.noTables())
		run.Out(ctx, "nft", "delete", "table", "bridge", c.table())
		os.RemoveAll("/run/transplant/br-tried")
	}
	clear()
	t.Cleanup(clear)
	setup := "link add " + device + " type dummy\naddr add 198.18.0.1/24 dev " + device + "\nlink set " + device + " up\nlink add br-tried type bridge\naddr add 198.19.0.1/24 dev br-tried\nlink set br-tried up\n"
	if _, err := run.In(ctx, setup, "ip", "-batch", "-"); err != nil {
		t.Fatal(err)
	}
	keepsJournalsIn(t)
	v := newVirtax(t, map[string][]thing{"machine": {{ID: "mch_1", Phase: "running", Labels: map[string]string{"transplant": mark}}}})
	if err := errors.Join(os.MkdirAll(c.dir(), 0o700), j.write()); err != nil {
		t.Fatal(err)
	}
	return j, v, a
}

// mayWait lets a gate be quiet: the kernel's settings for that are files of the test, because a container may not change the real ones.
func mayWait(t *testing.T) {
	was := neighbours
	neighbours = t.TempDir() + "/"
	t.Cleanup(func() { neighbours = was })
	if err := errors.Join(os.Mkdir(neighbours+"br-tried", 0o700), os.WriteFile(neighbours+"br-tried/mcast_solicit", []byte("3\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
}

// somebodyWatches is transplant watch, as far as others can tell.
func somebodyWatches(t *testing.T) {
	watch, err := watching(0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { watch.Close() })
}

// fillDisk lets no journal be written any more, until the function that it returns is called.
func fillDisk(t *testing.T, c *container) func() {
	full := filepath.Join(c.dir(), "journal.json.new")
	if err := os.Mkdir(full, 0o700); err != nil {
		t.Fatal(err)
	}
	return func() { os.Remove(full) }
}

func (c *container) gate(t *testing.T) owner {
	who, err := c.holds(t.Context())
	if err != nil {
		t.Error(err)
	}
	return who
}

// This host has restarted, there is no way to the machine yet, and somebody starts the old copy. Nobody may write to its old files.
func TestOldCopyWhileThereIsNoWay(t *testing.T) {
	j, _, _ := hasMoved(t, "virtax-try")
	if _, err := run.Out(t.Context(), "ip", "link", "del", "br-tried"); err != nil {
		t.Fatal(err)
	}
	d := newDocker(t, true)
	if err := Recover(t.Context(), j.Container.dir(), t.Logf); err == nil {
		t.Error("this test shows nothing: there is a way to the machine")
	}
	if d.running() {
		t.Error("the old copy runs on")
	}
}

// docker compose starts the rest of a stack once the old copy is healthy. Until then it runs on, but nobody reaches it.
func TestComposeWaitsForTheOldCopy(t *testing.T) {
	j, _, _ := hasMoved(t, "virtax-try")
	somebodyWatches(t)
	d := newDocker(t, true)
	d.labels = map[string]string{"com.docker.compose.project": "tried", "com.docker.compose.service": "db", "com.docker.compose.container-number": "1"}
	look := func() {
		t.Helper()
		Recover(t.Context(), j.Container.dir(), t.Logf) // there is no stand-in here to take its place
	}
	if look(); !d.off || !d.runs {
		t.Errorf("it is off its network: %v. It runs: %v", d.off, d.runs)
	}
	d.began = time.Now() // it had ended without its network, and Docker has started it again
	outSince.Store(j.Container.ID, seen{time.Now().Add(-121 * time.Second), time.Now()})
	if look(); d.runs {
		t.Error("it runs on")
	}
	for _, last := range []seen{{}, {time.Now().Add(-time.Hour), time.Now().Add(-50 * time.Minute)}} { // some time later somebody starts it once more
		d.runs = true
		if outSince.Store(j.Container.ID, last); last.first.IsZero() {
			outSince.Delete(j.Container.ID)
		}
		if look(); !d.runs {
			t.Error("docker compose waits for it, and it was stopped at once")
		}
	}
	outSince.Delete(j.Container.ID)
	runsUntil.Store(0)
}

// Somebody works on the container, as transplant back does, perhaps for minutes. Nobody may reach the old copy meanwhile either.
func TestOldCopyWhileSomebodyWorks(t *testing.T) {
	j, _, _ := hasMoved(t, "virtax-try")
	d := newDocker(t, true)
	held, err := lock(j.Container.dir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := Recover(t.Context(), j.Container.dir(), t.Logf); err != nil {
		t.Error(err)
	}
	if d.running() || !d.off {
		t.Errorf("the old copy is off its network: %v. It runs: %v", d.off, d.running())
	}
}

// Its journal cannot be written, but its clients can still be led to it, and the way there is made once only.
func TestFullDiskAfterARestart(t *testing.T) {
	j, _, _ := hasMoved(t, "virtax-try")
	newDocker(t, false)
	c := &j.Container
	c.Links[0].Bridge = "br-before" // the network has another bridge now
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	fillDisk(t, c)
	index := func() string {
		raw, _ := os.ReadFile("/sys/class/net/tptried/ifindex")
		return string(raw)
	}
	var first string
	for range 2 {
		if err := Recover(t.Context(), c.dir(), t.Logf); err != nil {
			t.Error(err)
		}
		if who, there := c.gate(t), index(); who != moved || there == "" {
			t.Errorf("the gate says %q, and the tunnel is %q", who, there)
		} else if first == "" {
			first = there
		} else if there != first {
			t.Error("the way is made anew each time")
		}
	}
}

// This host restarts in the middle of a way back. Until the machine from the point is settled, nobody may hear it.
func TestRestartOnTheWayBack(t *testing.T) {
	j, v, a := hasMoved(t, "virtax-try")
	mayWait(t)
	newDocker(t, false)
	c := &j.Container
	v.keep(map[string][]thing{"point": {fromPoint("pnt_there"), fromPoint("pnt_safe")}}) // the one that it goes on without is gone already
	j.Back = &back{Point: "pnt_there", Left: "mch_1", Safe: "pnt_safe"}
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	a.says["settle"] = errors.New("not yet")
	done := make(chan error, 1)
	go func() { done <- Recover(t.Context(), c.dir(), t.Logf) }()
	for !strings.Contains(a.heard(), "settle") {
		select {
		case err := <-done:
			t.Fatal("it did not come that far:", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if who := c.gate(t); who != quiet {
		t.Errorf("the gate says %q before the machine is settled", who)
	}
	a.Lock()
	a.says["settle"] = nil
	a.Unlock()
	if err := <-done; err != nil {
		t.Error(err)
	}
	now, err := readJournal(c.dir())
	if who := c.gate(t); err != nil || who != moved || now.Back != nil || len(v.ids("machine")) != 1 {
		t.Errorf("the gate says %q, machines %v, journal %+v, %v", who, v.ids("machine"), now, err)
	}
}

// It slept when this host restarted, and virtax has a way to a machine only while that runs. Nobody watches here, so it is woken.
func TestAsleepOverARestart(t *testing.T) {
	j, v, _ := hasMoved(t, "other-try")
	mayWait(t)
	newDocker(t, false)
	c := &j.Container
	j.Asleep = &asleep{Since: time.Now()}
	v.keep(map[string][]thing{"machine": {{ID: "mch_1", Phase: "hibernated", Labels: map[string]string{"transplant": "themark"}}}})
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	v.breaks("machine wake") // virtax is not there yet
	if err := Recover(t.Context(), c.dir(), t.Logf); err == nil || c.gate(t) != quiet {
		t.Errorf("the gate says %q, %v", c.gate(t), err)
	}
	if c.waitedFor(t.Context()) {
		t.Error("nobody came, and it would be woken for somebody")
	}
	v.breaks()
	if err := Recover(t.Context(), c.dir(), t.Logf); err != nil || c.gate(t) != moved || !strings.Contains(v.asked(), "machine wake mch_1") {
		t.Errorf("the gate says %q, %v", c.gate(t), err)
	}
}

// The disk of this host is full when a way back is settled. As long as that is not written down, nobody may be let in.
func TestSettledAndNotWritten(t *testing.T) {
	j, v, _ := hasMoved(t, "virtax-try")
	mayWait(t)
	newDocker(t, false)
	ctx, c := t.Context(), &j.Container
	if err := Recover(ctx, c.dir(), t.Logf); err != nil {
		t.Fatal(err)
	}
	j, _ = readJournal(c.dir())
	c = &j.Container
	v.keep(map[string][]thing{"point": {fromPoint("pnt_there"), fromPoint("pnt_safe")}})
	j.Back = &back{Point: "pnt_there", Left: "mch_1", Safe: "pnt_safe"}
	if err := errors.Join(j.write(), c.hush(ctx)); err != nil {
		t.Fatal(err)
	}
	empty := fillDisk(t, c)
	for range 3 { // as Back does
		if _, err := j.goBack(ctx, t.Logf); err == nil {
			t.Error("this test shows nothing: the journal is written")
		}
		if who := c.gate(t); who != quiet {
			t.Errorf("the gate says %q, and the journal knows nothing of it", who)
		}
	}
	empty()
	if _, err := j.goBack(ctx, t.Logf); err != nil || c.gate(t) != moved {
		t.Error(c.gate(t), err)
	}
	// The same when all that is left is to write that it is over.
	j.Back = &back{Point: "pnt_there", Left: "mch_1", Safe: "pnt_safe", Settled: true}
	empty = fillDisk(t, c)
	for range 2 {
		if _, err := j.goBack(ctx, t.Logf); err == nil || j.Back == nil {
			t.Error("a way back is over, and the journal does not say so:", err)
		}
	}
	empty()
	if _, err := j.goBack(ctx, t.Logf); err != nil || j.Back != nil {
		t.Error(err, j.Back)
	}
}

// The firewall is loaded anew between the commit and the end of a move.
func TestWipedAtTheEnd(t *testing.T) {
	j, _, _ := hasMoved(t, "virtax-try")
	newDocker(t, false)
	ctx, c := t.Context(), &j.Container
	if err := Recover(ctx, c.dir(), t.Logf); err != nil {
		t.Fatal(err)
	}
	j, _ = readJournal(c.dir())
	j.Step = "commit"
	if err := errors.Join(j.write(), nft(ctx, c.noTables())); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Recover(ctx, c.dir(), t.Logf); err != nil {
			t.Error(err)
		}
		if who := c.gate(t); who != moved {
			t.Errorf("the gate says %q", who)
		}
	}
	if _, held, err := find(ctx, "tried"); err != nil {
		t.Error(err)
	} else {
		held.Close()
	}
}

// The machine ended right after the commit, and nothing was heard. While the original gets the connection back, the copy starts.
func TestSpokeAfterAll(t *testing.T) {
	j, _, _ := hasMoved(t, "virtax-try")
	newDocker(t, false)
	ctx, c := t.Context(), &j.Container
	if err := Recover(ctx, c.dir(), t.Logf); err != nil {
		t.Fatal(err)
	}
	count := func(packets string) {
		if err := nft(ctx, "add table netdev "+c.table()+"\nadd chain netdev "+c.table()+" heard_0 { type filter hook ingress device \"tptried\" priority 0; }\nflush chain netdev "+c.table()+" heard_0\nadd rule netdev "+c.table()+" heard_0 counter packets "+packets+" bytes 0\n"); err != nil {
			t.Fatal(err)
		}
	}
	count("1")
	if err := c.takeBack(ctx, false); err == nil || c.gate(t) != moved {
		t.Errorf("it was heard, and the gate says %q: %v", c.gate(t), err)
	}
	count("0")
	if err := c.takeBack(ctx, false); err != nil || c.gate(t) != nobody {
		t.Errorf("it was not heard, and the gate says %q: %v", c.gate(t), err)
	}
	if out, err := run.Out(ctx, "nft", "list", "chain", "netdev", c.table(), "new_in_0"); err != nil || !strings.Contains(out, "policy drop") {
		t.Error("the copy could still speak:", out, err)
	}
}

// committed is a move that was cut off right after the commit. Nothing was heard from the copy yet, and the original is still there.
func committed(t *testing.T, d *fakeDocker) (*journal, fakeVirtax, *fakeAgent) {
	j, v, a := hasMoved(t, "virtax-try")
	ctx, c := t.Context(), &j.Container
	if err := Recover(ctx, c.dir(), t.Logf); err != nil {
		t.Fatal(err)
	}
	if err := nft(ctx, "add chain netdev "+c.table()+" heard_0 { type filter hook ingress device \"tptried\" priority 0; }\nflush chain netdev "+c.table()+" heard_0\nadd rule netdev "+c.table()+" heard_0 counter packets 0 bytes 0\n"); err != nil {
		t.Fatal(err)
	}
	j.Step, j.Boot = "commit", bootID()
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	if c.gate(t) != moved {
		t.Fatal("this test shows nothing: ", c.gate(t))
	}
	d.Lock()
	d.runs, d.off = true, false
	d.Unlock()
	return j, v, a
}

// refuses is a Docker that does not do one thing.
type refuses struct {
	http.RoundTripper
	what string
}

func (r refuses) RoundTrip(q *http.Request) (*http.Response, error) {
	if strings.HasSuffix(q.URL.Path, r.what) {
		return nil, errors.New("Docker does not do that now")
	}
	return r.RoundTripper.RoundTrip(q)
}

// The machine ended after it had written down that the copy may speak, and was never heard. The original gets the connection back, and
// then something fails. Whoever comes next must not believe the machine, which is up again by then: the original has gone on.
func TestTakenBackAndCutOff(t *testing.T) {
	for _, killed := range []bool{false, true} { // right after the gate was taken back, or only when the original has it again
		for _, restarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("killed %v, restarted %v", killed, restarted), func(t *testing.T) {
				d := newDocker(t, true)
				j, v, a := committed(t, d)
				ctx, c := t.Context(), &j.Container
				v.keep(map[string][]thing{"machine": {{ID: "mch_1", Phase: "stopped", Labels: map[string]string{"transplant": "themark"}}}})
				a.says["release"] = errors.New("no way")
				if killed {
					if err := c.takeBack(ctx, false); err != nil {
						t.Fatal(err)
					}
				}
				good := docker.Transport
				docker.Transport = refuses{good, "/update"}
				err := Recover(ctx, c.dir(), t.Logf)
				docker.Transport = good
				if err == nil || c.gate(t) != "" {
					t.Fatalf("this test shows nothing: %v, the gate says %q", err, c.gate(t))
				}
				v.keep(map[string][]thing{"machine": {{ID: "mch_1", Phase: "running", Labels: map[string]string{"transplant": "themark"}}}})
				delete(a.says, "release")
				if restarted {
					now, err := readJournal(c.dir())
					if err != nil {
						t.Fatal(err)
					}
					now.Boot = "the one before"
					if err := now.write(); err != nil {
						t.Fatal(err)
					}
				}
				if err := Recover(ctx, c.dir(), t.Logf); err != nil {
					t.Error(err)
				}
				if who := c.gate(t); who != "" || !d.running() {
					t.Errorf("the original had the connection back. Now the gate says %q, and that it runs is %v", who, d.running())
				}
				if _, err := os.Stat(c.dir()); err == nil {
					t.Error("the journal is still there")
				}
			})
		}
	}
}

// The machine started again right after the commit. The copy has no memory any more, and the original has all of it.
func TestMachineStartedAgainBeforeRelease(t *testing.T) {
	d := newDocker(t, true)
	j, _, a := committed(t, d)
	a.says["status"] = wire.Status{} // which is what the agent says then
	a.says["release"] = errors.New("it was never released")
	if err := Recover(t.Context(), j.Container.dir(), t.Logf); err != nil {
		t.Error(err)
	}
	if who := j.Container.gate(t); who != "" || !d.running() {
		t.Errorf("the gate says %q, and that the original runs is %v", who, d.running())
	}
}

// The journal says "commit", the gate is gone, and so is the machine: the move had failed, and whoever cleaned up after it was killed at the
// very end. Or both servers were one, and lost their power. Only virtax can say that there is no such machine any more, and one that does
// not answer has not said so. Then somebody has to say it who knows.
func TestNobodyLeftToAsk(t *testing.T) {
	const none, silent, hangs = "virtax has no such machine", "virtax does not answer", "virtax takes the question and never answers"
	const stopped, running, moving = "it has stopped", "it runs", "virtax takes it to another server"
	defer func(was time.Duration) { silence = was }(silence)
	silence = 500 * time.Millisecond
	for _, way := range []string{none, silent, hangs, stopped, running, moving} {
		for _, policy := range []string{"unless-stopped", "no"} {
			t.Run(way+", "+policy, func(t *testing.T) {
				d := newDocker(t, false)
				j, v, _ := hasMoved(t, "virtax-try")
				ctx, c := t.Context(), &j.Container
				j.Step, j.Machine.Agent = "commit", "127.0.0.1:1" // where nobody listens
				c.Restart.Name = policy
				if err := j.write(); err != nil {
					t.Fatal(err)
				}
				there := v.there()
				switch way {
				case none:
					v.keep(nil)
				case silent:
					v.breaks("machine")
				case hangs:
					v.hangs("machine")
				case stopped, moving:
					there["machine"][0].Phase = "stopped"
					if way == moving {
						there["machine"][0].Moving = "worker-2"
					}
					v.keep(there)
				}
				began := time.Now()
				err := Recover(ctx, c.dir(), t.Logf)
				if sure := way == none; sure != (err == nil) || !sure && !strings.Contains(err.Error(), "transplant recover tried --original") {
					t.Fatal(err)
				} else if !sure && d.running() {
					t.Fatal("the original goes on, and nobody has said that it may")
				} else if sure {
					return // by itself, and as its restart policy says
				}
				err = Original(ctx, "tried", false, t.Logf)
				if way == silent || way == hangs {
					if err == nil || !strings.Contains(err.Error(), "--original --yes") || d.running() {
						t.Errorf("virtax cannot say it, and that the original runs is %v: %v", d.running(), err)
					}
					err = Original(ctx, "tried", true, t.Logf)
				}
				_, still := os.Stat(c.dir())
				if way == running || way == moving {
					if err == nil || !strings.Contains(err.Error(), "vx machine stop mch_1 --force") || still != nil || d.running() || len(v.there()["machine"]) != 1 {
						t.Errorf("virtax says that the machine is there, and that the original runs is %v: %v", d.running(), err)
					}
				} else if err != nil || still == nil || !d.running() {
					t.Errorf("the journal is there: %v, and that the original runs is %v: %v", still == nil, d.running(), err)
				}
				if took := time.Since(began); took > 20*time.Second {
					t.Errorf("it took %v", took)
				}
			})
		}
	}
}

// The copy was heard, and then its machine is lost before the move is complete. By itself the original does not go on, because clients know
// more than it does. If somebody says that this machine will never run again, it does.
func TestOriginalOfALostMachine(t *testing.T) {
	defer func(was time.Duration) { patience = was }(patience)
	patience = 2 * time.Second
	d := newDocker(t, false)
	j, v, a := committed(t, d)
	ctx, c := t.Context(), &j.Container
	d.Lock()
	d.runs = false // its processes are not there in this test
	d.Unlock()
	c.Restart.Name = "no"
	if err := errors.Join(j.write(), nft(ctx, "flush chain netdev "+c.table()+" heard_0\nadd rule netdev "+c.table()+" heard_0 counter packets 5 bytes 0\n")); err != nil {
		t.Fatal(err)
	}
	a.says["release"], a.says["status"] = errors.New("it is lost"), errors.New("it is lost")
	if err := Original(ctx, "tried", false, t.Logf); err == nil || !strings.Contains(err.Error(), "vx machine stop mch_1 --force") || c.gate(t) != moved || d.running() {
		t.Errorf("virtax says that the machine runs. The gate says %q, and that the original runs is %v: %v", c.gate(t), d.running(), err)
	}
	there := v.there()
	there["machine"][0].Phase = "stopped"
	v.keep(there)
	delete(a.says, "status")
	if err := Original(ctx, "tried", false, t.Logf); err == nil || !strings.Contains(err.Error(), "answers, so it is not lost") || c.gate(t) != moved || d.running() {
		t.Errorf("the machine itself answers, whatever virtax says. The gate says %q, and that the original runs is %v: %v", c.gate(t), d.running(), err)
	}
	a.says["status"] = errors.New("it is lost")
	if err := Recover(ctx, c.dir(), t.Logf); err == nil || !strings.Contains(err.Error(), "transplant recover tried --original") || c.gate(t) != moved || d.running() {
		t.Errorf("nobody has said that it may. The gate says %q, and that the original runs is %v: %v", c.gate(t), d.running(), err)
	}
	if err := Original(ctx, "tried", false, t.Logf); err != nil || c.gate(t) != "" || !d.running() {
		t.Errorf("the gate says %q, and that the original runs is %v: %v", c.gate(t), d.running(), err)
	}
}

// The original goes on after a move that failed, early or late, and has ended by itself since, as a job does that is done. It is not done twice.
// But if somebody had given its machine up, and that was cut off, it has not gone on yet.
func TestOriginalThatHasEnded(t *testing.T) {
	for _, step := range []string{"copy", "taken back", "given up"} {
		t.Run(step, func(t *testing.T) {
			d := newDocker(t, false)
			j, _, _ := hasMoved(t, "virtax-try")
			ctx, c := t.Context(), &j.Container
			c.Restart.Name, j.Step, j.Boot = "no", step, bootID()
			if step == "given up" {
				j.Step, j.Lost = "taken back", true
			}
			if err := j.write(); err != nil {
				t.Fatal(err)
			}
			if err := Original(ctx, "tried", false, t.Logf); err != nil || d.running() != j.Lost {
				t.Errorf("that the original runs again is %v: %v", d.running(), err)
			}
			if _, err := os.Stat(c.dir()); err == nil {
				t.Error("the move is still there")
			}
		})
	}
}

// Somebody says that the original is to go on, but the machine can say that the copy was released, or the gate cannot be read, and may say
// it. Then that counts.
func TestOriginalButItHasMoved(t *testing.T) {
	d := newDocker(t, false)
	j, _, _ := hasMoved(t, "virtax-try")
	j.Step = "commit"
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", os.Getenv("FAKE_VIRTAX")) // where there is no nft
	if err := Original(t.Context(), "tried", false, t.Logf); err == nil {
		t.Error("nobody can read the gate, and it goes on")
	}
	if now, err := readJournal(j.Container.dir()); err != nil || now.Step != "commit" {
		t.Errorf("the journal says %q now: %v", now.Step, err)
	}
	t.Setenv("PATH", path)
	for range 2 { // the first one ends the move, and the second finds that it has ended
		if err := Original(t.Context(), "tried", false, t.Logf); err == nil || !strings.Contains(err.Error(), "has moved, and goes on in machine") {
			t.Errorf("the copy goes on, and it says %v", err)
		}
	}
	if who := j.Container.gate(t); who != moved || d.running() {
		t.Errorf("the gate says %q, and that the original runs is %v", who, d.running())
	}
	if err := Original(t.Context(), "another", false, t.Logf); err == nil {
		t.Error("there is no such move, and nobody says so")
	}
}

// virtax calls a machine stopped for a moment while it takes it from server to server. That is no dead one.
func TestDown(t *testing.T) {
	v := newVirtax(t, map[string][]thing{"machine": {{ID: "mch_1", Name: "one"}}})
	x := machine{ID: "mch_1", Name: "one"}
	for _, c := range []struct {
		phase, moving string
		down          bool
	}{{"running", "", false}, {"running", "worker-2", false}, {"stopped", "worker-2", false}, {"stopped", "", true}, {"hibernated", "", false}} {
		there := v.there()
		there["machine"][0].Phase, there["machine"][0].Moving = c.phase, c.moving
		v.keep(there)
		if x.down(t.Context()) != c.down {
			t.Errorf("%q, moving to %q: that it is down is %v", c.phase, c.moving, !c.down)
		}
	}
}

func TestHolds(t *testing.T) {
	for _, c := range []struct {
		memory      int64
		processes   int
		least, most time.Duration // what it may take without anything wrong, and what is too long for clients
	}{{100 << 20, 1, time.Second, 5 * time.Second}, {4 * gib, 20, 6 * time.Second, 9 * time.Second}, {gib, 300, 6 * time.Second, 10 * time.Second}} {
		if got := holds(c.memory, c.processes); got < c.least || got > c.most {
			t.Errorf("%d MiB, %d processes: %s", c.memory>>20, c.processes, got)
		}
	}
}

// The restore failed, so the disk says "commit" and the mover knows better. When the machine is removed, the disk has to know it too.
func TestSettledBeforeTheMachineGoes(t *testing.T) {
	newDocker(t, true)
	j, v, _ := hasMoved(t, "virtax-try")
	c := &j.Container
	j.Step, j.Boot = "commit", bootID()
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	j.Step, j.ahead = "restore", true
	seen := filepath.Join(t.TempDir(), "journal")
	real, _ := os.Readlink(filepath.Join(v.dir, "vx"))
	os.Mkdir(filepath.Join(v.dir, "real"), 0o700)
	if err := errors.Join(os.Remove(filepath.Join(v.dir, "vx")), os.Symlink(real, filepath.Join(v.dir, "real", "vx")),
		os.WriteFile(filepath.Join(v.dir, "vx"), []byte("#!/bin/sh\ncase \"$*\" in \"machine stop\"*|\"machine remove\"*) cp '"+filepath.Join(c.dir(), "journal.json")+"' '"+seen+"';; esac\nexec "+filepath.Join(v.dir, "real", "vx")+" \"$@\"\n"), 0o755)); err != nil {
		t.Fatal(err)
	}
	if err := j.undo(t.Context(), t.Logf); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(seen); err != nil || !strings.Contains(string(raw), "\"taken back\"") {
		t.Errorf("when the machine went, the journal said: %v %s", err, raw)
	}
}

// This host's disk is full. The original has to wait for the journal only if the machine could say later on that the copy was released.
func TestTakenBackWithAFullDisk(t *testing.T) {
	for _, released := range []bool{false, true} {
		d := newDocker(t, true)
		j, v, a := committed(t, d)
		a.says["status"] = wire.Status{Released: released, Move: "themark"}
		a.says["release"] = errors.New("no way")
		if released { // it was, just before it ended, and is up again. Nobody has heard it
			v.keep(map[string][]thing{"machine": {{ID: "mch_1", Phase: "stopped", Labels: map[string]string{"transplant": "themark"}}}})
		}
		if err := os.Mkdir(filepath.Join(j.Container.dir(), "journal.json.new"), 0o700); err != nil { // so nothing can be written there
			t.Fatal(err)
		}
		err := Recover(t.Context(), j.Container.dir(), t.Logf)
		if who := j.Container.gate(t); released != (err != nil) || released == (who == "") || !d.running() {
			t.Errorf("released %v: the gate says %q, and that the original runs is %v, %v", released, who, d.running(), err)
		}
	}
}

// Tidy looks at a list of notes, and by the time it comes to the last of them, that one's maker is done.
func TestTidyAndAFinishedFork(t *testing.T) {
	keepsJournalsIn(t)
	v := newVirtax(t, map[string][]thing{
		"machine": {{ID: "mch_a", Labels: map[string]string{"transplant-fork": "a"}}, {ID: "mch_b", Labels: map[string]string{"transplant-fork": "b"}}},
		"point": { // the second one was taken by somebody else of the first machine, and has got its label from virtax
			{ID: "pnt_a", Labels: map[string]string{"transplant-passing": "a"}}, {ID: "pnt_theirs", Labels: map[string]string{"transplant-fork": "a"}},
		},
		"port": {{ID: "prt_c", Labels: map[string]string{"transplant": "c"}}},
		"disk": {{ID: "dsk_c", Labels: map[string]string{"transplant": "c"}}},
	})
	if err := errors.Join(note("transplant-fork=a", "999999999 1"), note(passing+"a", "999999999 1"), making("transplant-fork=b"), note(onlyPorts+"transplant=c", "")); err != nil {
		t.Fatal(err)
	}
	// While what is left of a is removed, b is completed.
	real, _ := os.Readlink(filepath.Join(v.dir, "vx"))
	os.Mkdir(filepath.Join(v.dir, "real"), 0o700)
	if err := errors.Join(os.Remove(filepath.Join(v.dir, "vx")), os.Symlink(real, filepath.Join(v.dir, "real", "vx")),
		os.WriteFile(filepath.Join(v.dir, "vx"), []byte("#!/bin/sh\nrm -f '"+filepath.Join(journals, "left", "transplant-fork=b")+"'\nexec "+filepath.Join(v.dir, "real", "vx")+" \"$@\"\n"), 0o755)); err != nil {
		t.Fatal(err)
	}
	if err := Tidy(t.Context(), t.Logf); err != nil {
		t.Error(err)
	}
	if now := v.there(); len(now["machine"]) != 1 || now["machine"][0].ID != "mch_b" || len(now["point"]) != 1 || now["point"][0].ID != "pnt_theirs" || len(now["port"]) != 0 || len(now["disk"]) != 1 {
		t.Errorf("there is: %+v", now)
	}
	if left, _ := filepath.Glob(filepath.Join(journals, "left", "*")); len(left) != 0 {
		t.Error("notes are left:", left)
	}
}

// What this process has started for one container does not keep the lock of another.
func TestLockEndsWithItsOwner(t *testing.T) {
	dir := t.TempDir()
	held, err := lock(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	inherits := exec.Command("sleep", "9")
	if err := inherits.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { inherits.Process.Kill(); inherits.Wait() }()
	if _, err := lock(dir, 0); err == nil {
		t.Error("two have the lock")
	}
	held.Close()
	if held, err = lock(dir, 0); err != nil {
		t.Fatal(err)
	}
	held.Close()
	held.Close() // as a defer does after an earlier one
	(*holding)(nil).Close()
}

// A machine that moved gets an address that virtax gives to nobody by itself.
func TestFarAddress(t *testing.T) {
	block, seen := netip.MustParsePrefix("10.127.224.0/20"), []string{}
	for range 1000 {
		at := farIn(block.String())
		ip, err := netip.ParseAddr(at)
		if err != nil || !block.Contains(ip) || ip.Less(netip.MustParseAddr("10.127.232.0")) || at == "10.127.239.255" {
			t.Fatal(at, err)
		}
		seen = append(seen, at)
	}
	if slices.Sort(seen); len(slices.Compact(seen)) < 500 {
		t.Error("always the same ones")
	}
	for _, block := range []string{"", "10.0.0.0/30", "fd00::/64", "none"} {
		if at := farIn(block); at != "" {
			t.Errorf("%q: %s", block, at)
		}
	}
}

// The watcher hears of it when Docker starts the old copy, and need not find out at its next look.
func TestHearsOfTheOldCopy(t *testing.T) {
	j, _, _ := hasMoved(t, "virtax-try")
	d := newDocker(t, false)
	j.Rest = time.Hour // a reason to stay
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error)
	go func() { ended <- Watch(ctx, true, t.Logf) }()
	time.Sleep(time.Second) // its first look is over
	d.start()
	for began := time.Now(); d.running(); time.Sleep(10 * time.Millisecond) {
		if time.Since(began) > 2*time.Second {
			t.Error("the old copy runs on")
			break
		}
	}
	stop()
	if err := <-ended; err != nil {
		t.Error(err)
	}
}
