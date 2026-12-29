package mover

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/wire"
)

// fakeVirtax takes virtax's place: this same program, called vx. What there is of each kind is in one file, and what it was asked in
// another. A command that a third one names does not work.
type fakeVirtax struct{ dir string }

var errMissing = errors.New("there is no such thing")

func TestMain(m *testing.M) {
	if dir := os.Getenv("FAKE_VIRTAX"); dir != "" && filepath.Base(os.Args[0]) == "vx" {
		if err := (fakeVirtax{dir}).answer(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "vx:", err)
			if errors.Is(err, errMissing) {
				os.Exit(3)
			}
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func newVirtax(t *testing.T, there map[string][]thing) fakeVirtax {
	s := fakeVirtax{t.TempDir()}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(s.dir, "vx")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_VIRTAX", s.dir)
	t.Setenv("PATH", s.dir+":"+os.Getenv("PATH"))
	t.Setenv("GORACE", "atexit_sleep_ms=0") // or with the race detector each vx takes a second to end
	s.keep(there)
	return s
}

func (s fakeVirtax) keep(there map[string][]thing) {
	raw, _ := json.Marshal(there)
	os.WriteFile(filepath.Join(s.dir, "there"), raw, 0o600)
}

func (s fakeVirtax) there() (there map[string][]thing) {
	raw, _ := os.ReadFile(filepath.Join(s.dir, "there"))
	json.Unmarshal(raw, &there)
	return there
}

// breaks lets commands fail that have one of these in them. None: all work again.
func (s fakeVirtax) breaks(commands ...string) {
	os.WriteFile(filepath.Join(s.dir, "broken"), []byte(strings.Join(commands, "\n")), 0o600)
}

// hangs lets it take these questions and never answer.
func (s fakeVirtax) hangs(commands ...string) {
	os.WriteFile(filepath.Join(s.dir, "silent"), []byte(strings.Join(commands, "\n")), 0o600)
}

func (s fakeVirtax) asked() string {
	raw, _ := os.ReadFile(filepath.Join(s.dir, "asked"))
	return string(raw)
}

func (s fakeVirtax) answer(args []string) error {
	args = slices.DeleteFunc(args, func(a string) bool { return a == "--json" })
	command := strings.Join(args, " ")
	log, err := os.OpenFile(filepath.Join(s.dir, "asked"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	silent, _ := os.ReadFile(filepath.Join(s.dir, "silent"))
	for _, b := range strings.Split(string(silent), "\n") {
		if b != "" && strings.Contains(command, b) {
			time.Sleep(time.Minute)
		}
	}
	unix.Flock(int(log.Fd()), unix.LOCK_EX) // one after the other
	fmt.Fprintln(log, command)
	broken, _ := os.ReadFile(filepath.Join(s.dir, "broken"))
	for _, b := range strings.Split(string(broken), "\n") {
		if b != "" && strings.Contains(command, b) {
			return fmt.Errorf("%s does not work now", b)
		}
	}
	there, kind := s.there(), args[0]
	labels, name, point := map[string]string{}, "", ""
	for i := range args[:len(args)-1] {
		switch args[i] {
		case "--label":
			label, value, _ := strings.Cut(args[i+1], "=")
			labels[label] = value
		case "--name":
			name = args[i+1]
		case "--point":
			point = args[i+1]
		}
	}
	find := func(kind, id string) int {
		return slices.IndexFunc(there[kind], func(x thing) bool { return x.ID == id })
	}
	at := -1
	if len(args) > 2 {
		at = find(kind, args[2])
	}
	// As virtax does: who names no labels gets those of the machine, the point or the disk that it is from.
	inherit := func(kind, id string) {
		if i := find(kind, id); i >= 0 && len(labels) == 0 {
			labels = there[kind][i].Labels
		}
	}
	switch args[1] {
	case "list":
		found := slices.DeleteFunc(there[kind], func(x thing) bool {
			for label, value := range labels {
				if x.Labels[label] != value {
					return true
				}
			}
			return false
		})
		return json.NewEncoder(os.Stdout).Encode(map[string]any{kind + "s": append([]thing{}, found...)})
	case "copy", "create", "capture":
		switch args[1] {
		case "copy":
			inherit("disk", args[2])
		case "create":
			inherit("point", point)
		case "capture":
			inherit("machine", args[2])
			kind = "point"
		}
		x := thing{ID: fmt.Sprintf("new_%s_%d", kind, len(strings.Split(s.asked(), "\n"))), Name: name, Labels: labels, Phase: "running", Ready: true}
		there[kind] = append(there[kind], x)
		s.keep(there)
		return json.NewEncoder(os.Stdout).Encode(x)
	case "get", "remove", "stop", "release", "update":
		if at < 0 {
			return fmt.Errorf("%w: %s %s", errMissing, kind, args[2])
		}
		if args[1] == "get" {
			return json.NewEncoder(os.Stdout).Encode(struct {
				thing
				At string `json:"address"`
			}{there[kind][at], "198.18.0.2"})
		} else if args[1] == "update" {
			if len(labels) > 0 {
				there[kind][at].Labels = labels
			}
			s.keep(there)
		} else if args[1] != "stop" {
			there[kind] = slices.Delete(there[kind], at, at+1)
			s.keep(there)
		}
	}
	return nil
}

// fakeAgent takes the place of the agent in the machine. It notes what it was asked, and says what it is told to.
type fakeAgent struct {
	sync.Mutex
	token string
	at    string
	says  map[string]any
	asked []string
}

func newAgent(t *testing.T) *fakeAgent {
	a := &fakeAgent{token: "0123456789abcdef0123456789abcdef", says: map[string]any{}}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	a.at = l.Addr().String()
	go func() {
		for {
			raw, err := l.Accept()
			if err != nil {
				return
			}
			conn, err := wire.Accept(raw.(*net.TCPConn), a.token)
			if err != nil {
				continue
			}
			var q wire.Request
			wire.Read(conn, &q)
			a.Lock()
			a.asked = append(a.asked, strings.TrimSpace(q.Op+" "+string(q.Args)))
			said := a.says[q.Op]
			a.Unlock()
			var reply wire.Reply
			if err, bad := said.(error); bad {
				reply.Error = err.Error()
			} else {
				reply.Result, _ = json.Marshal(said)
			}
			wire.Write(conn, reply)
			conn.Close()
		}
	}()
	return a
}

func (a *fakeAgent) heard() string {
	a.Lock()
	defer a.Unlock()
	return strings.Join(a.asked, "\n")
}

// keepsJournalsIn lets this program keep what it knows somewhere else, for one test.
func keepsJournalsIn(t *testing.T) string {
	was := journals
	journals = t.TempDir()
	t.Cleanup(func() { journals = was })
	return journals
}
