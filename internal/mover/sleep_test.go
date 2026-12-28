package mover

import (
	"encoding/json"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"transplant/internal/tcp"
	"transplant/internal/wire"
)

func TestNeeded(t *testing.T) {
	here, there := netip.MustParseAddrPort("172.17.0.2:5432"), netip.MustParseAddrPort("192.0.2.2:40000")
	s := asleep{Connections: []tcp.Connection{{Here: here, There: there, Acked: 1000, Next: 1000, Expects: 5000}}}
	packet := func(change func(*tcp.Segment)) []byte {
		q := tcp.Segment{From: there, To: here, Seq: 4999, Ack: 1000, Flags: tcp.ACK}
		change(&q)
		p := q.Packet()
		p[3] = byte(len(p) + q.Data) // the kernel's part
		return append(p, make([]byte, q.Data)...)
	}
	for _, c := range []struct {
		what          string
		change        func(*tcp.Segment)
		yes, answered bool
	}{
		{"a probe", func(q *tcp.Segment) {}, false, true},
		{"a probe with a byte", func(q *tcp.Segment) { q.Data = 1 }, false, true},
		{"a confirmation once more", func(q *tcp.Segment) { q.Seq = 5000 }, false, false},
		{"a question", func(q *tcp.Segment) { q.Seq, q.Data, q.Flags = 5000, 20, tcp.ACK|tcp.PSH }, true, false},
		{"a question that had arrived, asked again", func(q *tcp.Segment) { q.Seq, q.Data = 4980, 20 }, true, false},
		{"the end", func(q *tcp.Segment) { q.Seq, q.Flags = 5000, tcp.ACK|tcp.FIN }, true, false},
		{"a new client", func(q *tcp.Segment) { q.From, q.Flags = netip.MustParseAddrPort("192.0.2.2:40001"), tcp.SYN }, true, false},
	} {
		if why, yes, answer := s.needed(packet(c.change)); yes != c.yes || len(answer) > 0 != c.answered {
			t.Errorf("%s: wakes it: %v (%s), answered: %v", c.what, yes, why, answer)
		}
	}
	if _, yes, _ := s.needed([]byte("no packet")); !yes {
		t.Error("what it does not understand has to wake it")
	}
}

func TestRested(t *testing.T) {
	const long = 10 * time.Second
	idle := wire.Idle{Quiet: time.Hour, Events: 7}
	for name, disturb := range map[string]func(*wire.Idle){
		"nothing": func(*wire.Idle) {}, "a new connection": func(i *wire.Idle) { i.Events = 8 }, "somebody waits": func(i *wire.Idle) { i.Asked = 1 },
		"somebody came straight there": func(i *wire.Idle) { i.Direct = 1 },
		"it works":                     func(i *wire.Idle) { i.CPU = time.Second }, "something was said": func(i *wire.Idle) { i.Quiet = time.Second },
	} {
		var r restless
		began := time.Now()
		slept := 0
		for s := range 15 { // seconds
			now := idle
			if s >= 6 && name != "nothing" {
				now.Events, now.CPU, now.Direct = 7, 0, 0
				if s == 6 {
					disturb(&now)
				} else if name == "it works" {
					now.CPU = time.Second
				} else if name == "a new connection" {
					now.Events = 8
				} else if name == "something was said" {
					now.Quiet = time.Duration(s-5) * time.Second
				}
			}
			if r.rested(now, began.Add(time.Duration(s)*time.Second), long) {
				slept = s
				break
			}
		}
		if want := map[bool]int{true: 10, false: 0}[name == "nothing"]; slept != want {
			t.Errorf("%s after 6 s: it may sleep after %d s, and not after %d s", name, slept, want)
		}
	}
}

// Two containers on one bridge are waited for, and one of them is done first.
func TestPatience(t *testing.T) {
	const setting = "/proc/sys/net/ipv4/neigh/tptest/mcast_solicit"
	if os.Getuid() != 0 || exec.Command("ip", "link", "add", "tptest", "type", "bridge").Run() != nil {
		t.Skip("cannot make a bridge")
	}
	defer exec.Command("ip", "link", "del", "tptest").Run()
	if err := os.WriteFile(setting, []byte("5"), 0); err != nil {
		t.Skip(err)
	}
	one, two := container{ID: "111111111111"}, container{ID: "222222222222"}
	one.Links = []link{{Bridge: "tptest"}}
	two.Links = one.Links
	for i, step := range []struct {
		c    *container
		long bool
		want string
	}{{&one, false, "5"}, {&one, true, "3600"}, {&two, true, "3600"}, {&one, true, "3600"}, {&one, false, "3600"}, {&one, false, "3600"}, {&two, false, "5"}, {&two, false, "5"}} {
		if err := step.c.patience(step.long); err != nil {
			t.Fatal(err)
		}
		if raw, _ := os.ReadFile(setting); strings.TrimSpace(string(raw)) != step.want {
			t.Fatalf("after step %d it is %s, and not %s", i, raw, step.want)
		}
	}
}

// When a watcher ends by itself, its lock must be free, so that the next one can watch.
func TestWatchEnds(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	if len(Journals()) > 0 {
		t.Skip("something has moved from this host")
	}
	// A move that is under way, by a process that is there: a watcher leaves it alone, and does not wait for its end.
	c := container{ID: "333333333333", Name: "x"}
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer other.Wait()
	defer other.Process.Kill()
	held, err := claim(c.dir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	defer os.RemoveAll(c.dir())
	j := journal{Container: c, Boot: bootID(), Step: "files", Mover: other.Process.Pid, Since: Started(other.Process.Pid)}
	if err := j.write(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- Watch(t.Context(), false, t.Logf) }()
	select {
	case err := <-ended:
		if err != nil || Watched() {
			t.Fatalf("it ended with %v, and somebody watches: %v", err, Watched())
		}
	case <-time.After(25 * time.Second):
		t.Fatal("it does not end")
	}
}

func TestEgress(t *testing.T) {
	for said, want := range map[string]string{
		`true`: "deny 192.0.2.1/32 udp 4791", ``: "deny 192.0.2.1/32 udp 4791", `false`: "none",
		`[{"action":"deny","to":"0.0.0.0/0","protocol":"tcp","ports":[25,{"from":8000,"to":8100}]},{"action":"allow","to":"0.0.0.0/0"}]`: "deny 192.0.2.1/32 udp 4791;deny 0.0.0.0/0 tcp 25,8000-8100;allow 0.0.0.0/0",
	} {
		device := `{"kind":"net","name":"eth0"}`
		if said != "" {
			device = `{"kind":"net","name":"eth0","egress":` + said + `}`
		}
		var p thing
		if err := json.Unmarshal([]byte(`{"shape":{"devices":[{"kind":"block","name":"boot"},`+device+`]}}`), &p); err != nil {
			t.Fatal(err)
		}
		args, err := p.egress("deny 192.0.2.1/32 udp 4791")
		if got := strings.ReplaceAll(strings.ReplaceAll(strings.Join(args, ";"), "--egress;", ""), "eth0=", ""); err != nil || got != want {
			t.Errorf("%s: %s, not %s (%v)", said, got, want, err)
		}
	}
}
