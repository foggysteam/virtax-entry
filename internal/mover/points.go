package mover

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/run"
	"transplant/internal/tcp"
	"transplant/internal/wire"
)

// What virtax can do with a machine, done with a container that lives in one. All that is made here says by a label whose it
// is, so nothing has to be kept on this host.

// thing is a machine, a disk, a point or a port, as vx tells it.
type thing struct {
	ID, Name, Phase, Made, Address, Range, Protocol string
	On, Moving                                      string // the worker of a machine, if it is on one, and the one that it goes to
	Ready                                           bool
	Port                                            int
	Labels                                          map[string]string
	Disks                                           []struct{ Name, Disk string } // of a point
	Shape                                           struct {
		Devices []struct {
			Kind, Name, Address, Disk, Network string
			Egress                             json.RawMessage // true, false, or rules
		}
	}
	To struct {
		Net  string
		Port int
	}
}

// egress says, for vx machine create, what a machine that carries on from a point may send out: what the point's could, after
// the rules first. virtax tries them in order, and lets out what none of them is about.
func (t thing) egress(first ...string) ([]string, error) {
	var rules []struct {
		Action, To, Protocol string
		Ports                []json.RawMessage
	}
	for _, d := range t.Shape.Devices {
		switch said := string(d.Egress); {
		case d.Kind != "net" || said == "" || said == "true" || said == "null":
		case said == "false":
			return []string{"--egress", "eth0=none"}, nil
		default:
			if err := json.Unmarshal(d.Egress, &rules); err != nil {
				return nil, fmt.Errorf("what %s may send out: %w", t.Name, err)
			}
		}
	}
	for _, r := range rules {
		var ports []string
		for _, p := range r.Ports {
			var span struct{ From, To int }
			if json.Unmarshal(p, &span) == nil {
				p = fmt.Appendf(nil, "%d-%d", span.From, span.To)
			}
			ports = append(ports, string(p))
		}
		first = append(first, strings.Join(strings.Fields(r.Action+" "+r.To+" "+r.Protocol+" "+strings.Join(ports, ",")), " "))
	}
	if len(first) == 0 {
		return []string{"--egress", "eth0=all"}, nil
	}
	var args []string
	for _, r := range first {
		args = append(args, "--egress", "eth0="+r)
	}
	return args, nil
}

func (t thing) network() string {
	for _, d := range t.Shape.Devices {
		if d.Kind == "net" {
			return d.Network
		}
	}
	return ""
}

func (t thing) address() string {
	for _, d := range t.Shape.Devices {
		if d.Kind == "net" {
			return d.Address
		}
	}
	return ""
}

// list asks for all things of a kind that have a label. The oldest comes first.
func list(ctx context.Context, kind, label string) ([]thing, error) {
	all := map[string]json.RawMessage{}
	if err := vx(ctx, &all, kind, "list", "--label", label); err != nil {
		return nil, err
	}
	var found []thing
	if err := json.Unmarshal(all[kind+"s"], &found); err != nil {
		return nil, fmt.Errorf("vx %s list: %w", kind, err)
	}
	slices.SortFunc(found, func(a, b thing) int { return strings.Compare(a.Made, b.Made) })
	return slices.DeleteFunc(found, func(t thing) bool {
		return (kind == "machine" || kind == "disk") && t.Labels[itsOwn] != "" && t.Labels[itsOwn] != t.ID
	}), nil
}

// itsOwn is a label that says which machine or disk it was put on. virtax hands labels on, unless others are named: from a machine to a
// point that somebody takes of it, from there to the machine that they make of that, and from a disk to its copies. So whatever has the
// ID of another one there belongs to somebody else, and list leaves it out. It must never be removed, nor taken for one of ours.
const itsOwn = "transplant-is"

// sign puts that label on a machine or a disk that was just made, beside those that it was made with.
func sign(ctx context.Context, kind, id string, labels ...string) error {
	words := []string{kind, "update", id}
	for _, l := range append(slices.Clone(labels), itsOwn+"="+id) {
		words = append(words, "--label", l)
	}
	return vx(ctx, nil, words...)
}

func of(id string) string { return "transplant-of=" + id[:12] }

// find looks for a container that has moved, and keeps everybody else from working on it.
func find(ctx context.Context, name string) (*journal, *holding, error) {
	for _, dir := range Journals() {
		j, err := readJournal(dir)
		if err != nil {
			return nil, nil, err
		}
		if j.Container.Name != name {
			continue
		}
		held, err := lock(dir, 10*time.Second)
		if err != nil {
			return nil, nil, err
		}
		if j, err = readJournal(dir); err != nil {
			held.Close()
			return nil, nil, err
		}
		if who, err := j.owner(ctx); err != nil || !who.left() || j.Step != "done" {
			held.Close()
			return nil, nil, errors.Join(err, fmt.Errorf("a move of %s did not end. Run: transplant recover", name))
		}
		if j.Back != nil {
			held.Close()
			return nil, nil, fmt.Errorf("%s was on its way back to a point. Run: transplant recover", name)
		}
		if j.Leaving != "" {
			held.Close()
			return nil, nil, fmt.Errorf("%s was about to leave this host. Run: transplant recover", name)
		}
		return j, held, nil
	}
	return nil, nil, fmt.Errorf("%s: %w", name, errNotMoved)
}

var errNotMoved = errors.New("it has not moved into a machine")

type Point struct {
	Name  string    `json:"name"`
	Taken time.Time `json:"taken"`
	ID    string    `json:"id"`
}

func pointsOf(ctx context.Context, id string) ([]Point, error) {
	all, err := list(ctx, "point", of(id))
	var points []Point
	for _, p := range all {
		taken, _ := time.Parse(time.RFC3339, p.Made)
		points = append(points, Point{Name: p.Name, Taken: taken, ID: p.ID})
	}
	return points, err
}

// capture keeps the container as it is at this moment. It runs on meanwhile.
// It is of the moment of the call, and may be used once it is written.
func (j *journal) capture(ctx context.Context, name string, labels ...string) (*Point, error) {
	all, err := pointsOf(ctx, j.Container.ID)
	if err != nil {
		return nil, err
	}
	taken := func(name string) bool {
		return slices.ContainsFunc(all, func(p Point) bool { return p.Name == name })
	}
	if base, ok := strings.CutSuffix(name, "#"); ok {
		for n := 1; ; n++ {
			if name = fmt.Sprint(base, n); !taken(name) {
				break
			}
		}
	} else if taken(name) {
		return nil, fmt.Errorf("%s has a point %s already", j.Container.Name, name)
	}
	var p thing
	limited, cancel := context.WithTimeoutCause(ctx, 2*time.Minute, errors.New("virtax did not take a point within two minutes"))
	defer cancel()
	words := []string{"machine", "capture", j.Machine.ID, "--name", name, "--label", of(j.Container.ID)}
	for _, l := range labels {
		words = append(words, "--label", l)
	}
	if err := vx(limited, &p, words...); err != nil {
		if limited.Err() != nil { // virtax may have taken it all the same
			err = context.Cause(limited)
			all, _ := pointsOf(context.WithoutCancel(ctx), j.Container.ID)
			for _, p := range all {
				if p.Name == name {
					err = errors.Join(err, p.remove(ctx))
				}
			}
		}
		return nil, err
	}
	at, _ := time.Parse(time.RFC3339, p.Made)
	return &Point{Name: name, Taken: at, ID: p.ID}, nil
}

// written waits until virtax has written a point down. If it does not get that far, nothing is left of the point.
func (p *Point) written(ctx context.Context, most time.Duration) error {
	limited, cancel := context.WithTimeoutCause(ctx, most, fmt.Errorf("virtax did not write %s down within %s. Is its storage pool full? vx cluster pool shows it", p.Name, most))
	defer cancel()
	err := vx(limited, nil, "point", "wait", p.ID)
	if err == nil {
		return nil
	}
	if limited.Err() != nil {
		err = context.Cause(limited)
	}
	return errors.Join(err, p.remove(ctx))
}

// remove takes a point away, also when whoever wanted it does not wait any more.
func (p *Point) remove(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := vx(ctx, nil, "point", "remove", p.ID); err != nil {
		return fmt.Errorf("the point %s is left over: %w", p.Name, err)
	}
	return nil
}

// Keep takes a point of a container that has moved.
func Keep(ctx context.Context, container, name string) (*Point, error) {
	j, held, err := find(ctx, container)
	if err != nil {
		return nil, err
	}
	defer held.Close()
	if name == "" {
		name = "point-#"
	}
	alone, err := j.room(ctx, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer alone.Close()
	p, err := j.capture(ctx, name)
	if err != nil {
		return nil, err
	}
	held.Close() // it has its moment. If the container sleeps, somebody may need it while the point is written
	return p, p.written(ctx, 10*time.Minute)
}

// Points lists what a container can go back to.
func Points(ctx context.Context, container string) ([]Point, error) {
	id, err := identify(ctx, container)
	if err != nil {
		return nil, err
	}
	return pointsOf(ctx, id)
}

// identify finds the container's ID, whether it has moved or is still in Docker.
func identify(ctx context.Context, name string) (string, error) {
	for _, dir := range Journals() {
		if j, err := readJournal(dir); err == nil && j.Container.Name == name {
			return j.Container.ID, nil
		}
	}
	i, err := inspect(ctx, name)
	if err != nil {
		return "", err
	}
	return i.ID, nil
}

func (j *journal) point(ctx context.Context, name string) (*thing, error) {
	all, err := list(ctx, "point", of(j.Container.ID))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, p := range all {
		if p.Name == name || p.ID == name {
			return &p, nil
		}
		names = append(names, p.Name)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%s has no points yet. Run: transplant point %s", j.Container.Name, j.Container.Name)
	}
	return nil, fmt.Errorf("%s has no point %s. It has %s", j.Container.Name, name, strings.Join(names, ", "))
}

// carryOn makes a machine that carries on from a point: a copy of its boot disk, and its memory.
func carryOn(ctx context.Context, p *thing, name, address string, egress []string, labels ...string) (*machine, error) {
	i := slices.IndexFunc(p.Disks, func(d struct{ Name, Disk string }) bool { return d.Name == "boot" })
	if i < 0 {
		return nil, fmt.Errorf("the point %s has no boot disk", p.Name)
	}
	labelled := []string{"--name", name}
	for _, l := range labels {
		labelled = append(labelled, "--label", l)
	}
	var disk named
	if err := vx(ctx, &disk, append([]string{"disk", "copy", p.Disks[i].Disk}, labelled...)...); err != nil {
		return nil, err
	}
	unneeded := func(err error) error { return errors.Join(err, vx(ctx, nil, "disk", "remove", disk.ID)) }
	limited, cancel := context.WithTimeoutCause(ctx, 2*time.Minute, errSlow)
	defer cancel()
	signed := make(chan error, 1)
	go func() { signed <- sign(ctx, "disk", disk.ID, labels...) }()
	err := vx(limited, nil, "disk", "wait", disk.ID)
	if err = errors.Join(cmp.Or(context.Cause(limited), err), <-signed); err != nil {
		return nil, unneeded(err)
	}
	at := "eth0=" + p.network()
	if address != "" {
		at += ":" + address
	}
	x := &machine{Name: name}
	id, err := create(ctx, slices.Concat([]string{disk.ID, "--point", p.ID, "--net", at}, egress, labelled)...)
	if err != nil {
		if by := whoHas(ctx, address); by != "" {
			err = fmt.Errorf("another machine, %s, has got its address %s meanwhile, and this one cannot go on with another. Remove that one: %w", by, address, err)
		}
		return nil, unneeded(err)
	}
	x.ID = id
	go func() { signed <- sign(ctx, "machine", id, labels...) }()
	err = x.started(ctx)
	if err = errors.Join(err, <-signed); err != nil {
		return nil, errors.Join(err, scrap(ctx, id))
	}
	return x, nil
}

// pool is what virtax says about the storage of all its workers.
type pool struct {
	Volumes []struct {
		Size, Used, Handed uint64
		By                 []struct {
			Node         string
			Handed, Used uint64
		}
	}
}

var (
	errFull    = errors.New("virtax's storage pool has too little room")
	errWriting = errors.New("the memory of another container is being written down right now. Try again in a moment")
)

const gib = 1 << 30

// left is the storage that the machines of one worker can still have, and how much of that virtax keeps for what is new. Once no more is
// free than it keeps, the writes of a disk that is there already wait.
type left struct {
	worker     string
	free, kept uint64
	known      bool // whether virtax has said anything about a pool
}

// at reckons as virtax does (place_for and kept in worker/bin/src/state.rs). A worker has what it was handed of the pool, and what nobody
// was handed yet. What other workers have left is of no use to it. 5% are kept, but at least 64 GiB, and at most a quarter.
func (p pool) at(worker string) left {
	var size, all, used uint64
	for _, v := range p.Volumes {
		size += v.Size
		all += v.Size - min(v.Handed, v.Size)
		if len(v.By) == 0 {
			used += v.Used
		}
		for _, by := range v.By {
			if by.Node == worker {
				all, used = all+by.Handed, used+by.Used
			}
		}
	}
	return left{worker, all - min(used, all), min(max(all/20, 64*gib), all/4), size > 0}
}

// best is the worker with the most room. It is for a machine that is on none yet. One that was handed nothing is not named.
func (p pool) best() left {
	best := p.at("")
	for _, v := range p.Volumes {
		for _, by := range v.By {
			if l := p.at(by.Node); l.free-min(l.kept, l.free) > best.free-min(best.kept, best.free) {
				best = l
			}
		}
	}
	return best
}

func (l left) on() string {
	if l.worker == "" {
		return ""
	}
	return " for the machines on " + l.worker
}

// takes says whether there is room for this much more, and what is wrong if not.
func (l left) takes(more uint64, what string) error {
	if !l.known || more+l.kept < l.free {
		return nil
	}
	return fmt.Errorf("%w: %.1f GiB are free%s, %s may take %.1f GiB, and once no more than %.1f GiB are left, everything that machines write waits. vx cluster pool shows it",
		errFull, float64(l.free)/gib, l.on(), what, float64(more)/gib, float64(l.kept)/gib)
}

// spare is what a move leaves of the pool, so that it can still end, and take its machine away again.
const spare = gib / 4

// lasts says whether there will still be room when somebody looks again, if it goes on losing as much as this until then.
func (l left) lasts(lost uint64) error {
	if !l.known || l.kept+spare+2*lost < l.free {
		return nil
	}
	return fmt.Errorf("%w: only %.1f GiB are free%s, and once no more than %.1f GiB are left, everything that machines write waits. So this ends before that. vx cluster pool shows it",
		errFull, float64(l.free)/gib, l.on(), float64(l.kept)/gib)
}

// until says how much will go in the time to come, if so much went in the time before.
func until(lost uint64, before, next time.Duration) uint64 {
	return uint64(float64(lost) * next.Seconds() / max(before, time.Second).Seconds())
}

// roomFor asks virtax how much storage a machine can still have, or without a machine, how much there is at best. A virtax that cannot say
// it, or does not answer, stops nobody.
func roomFor(ctx context.Context, machine string) (left, bool) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var p pool
	if vx(ctx, &p, "cluster", "pool") != nil {
		return left{}, false
	}
	if machine == "" {
		return p.best(), true
	}
	var x thing
	if vx(ctx, &x, "machine", "get", machine) != nil {
		return left{}, false
	}
	if x.On == "" { // it sleeps, and wakes wherever there is room
		return p.best(), true
	}
	return p.at(x.On), true
}

// toWrite makes sure that the memory of a machine can be written down. That may use what virtax keeps for what is new, but the writes of
// a disk that is there already may not. They would wait then, without an end and without an error, and with them this container and its
// neighbours. Until the file is closed, nobody else on this host begins with that, because two could each find room for one.
func toWrite(ctx context.Context, machine string, wait time.Duration) (*holding, error) {
	alone, err := claim(filepath.Join(journals, "pool"), wait)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, errWriting
	} else if err != nil {
		return nil, err
	}
	limited, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var x struct{ Shape struct{ Memory uint64 } }
	if l, ok := roomFor(ctx, machine); ok && vx(limited, &x, "machine", "get", machine) == nil {
		if err := l.takes(x.Shape.Memory, "the memory of this machine"); err != nil {
			alone.Close()
			return nil, err
		}
	}
	return alone, nil
}

func (j *journal) room(ctx context.Context, wait time.Duration) (*holding, error) {
	return toWrite(ctx, j.Machine.ID, wait)
}

// calm waits until the container's machine answers at once again, for half a second on end, and says how long that took and whether
// it does. After 5 seconds it waits no more. After a
// point it is slow for a moment, because it has to fetch its memory anew. Machines that start from the point in that moment take
// the same processors, and then the clients wait for seconds. An answer took usual before.
func (j *journal) calm(ctx context.Context, usual time.Duration) (took time.Duration, calm bool) {
	limited, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	began := time.Now()
	for since := began; time.Since(since) < 500*time.Millisecond && limited.Err() == nil; {
		if took, err := j.answer(limited); err != nil || took > 2*usual+50*time.Millisecond {
			since = time.Now()
		}
		select {
		case <-limited.Done():
		case <-time.After(20 * time.Millisecond):
		}
	}
	return time.Since(began), limited.Err() == nil
}

// answer says how long the machine's agent takes to say something.
func (j *journal) answer(ctx context.Context) (time.Duration, error) {
	asked := time.Now()
	err := j.Machine.client().Call(ctx, "status", struct{}{}, nil)
	return time.Since(asked), err
}

// create makes a machine. If there is no room, it waits a little: the memory of one that was just removed comes back later.
func create(ctx context.Context, args ...string) (string, error) {
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		var made named
		err := vx(ctx, &made, append([]string{"machine", "create"}, args...)...)
		var ended *exec.ExitError
		if err == nil || !errors.As(err, &ended) || ended.ExitCode() != 5 || time.Now().After(end) {
			return made.ID, err
		}
	}
}

// whoHas finds the machine that has an address.
func whoHas(ctx context.Context, address string) string {
	var all struct{ Machines []json.RawMessage }
	if address == "" || vx(ctx, &all, "machine", "list") != nil {
		return ""
	}
	for _, raw := range all.Machines {
		var m thing
		if json.Unmarshal(raw, &m) == nil && addressIn(raw) == address {
			return m.Name + " (" + m.ID + ")"
		}
	}
	return ""
}

// passing is the label of a point that only forks start from. A point that somebody takes of a machine without naming labels gets those
// of the machine, so points are removed by this label only, which no machine has.
const passing = "transplant-passing="

// remove ends everything that has a label, or only things of some kinds. A virtax that takes a question or an order and never answers must not
// hold up the one who asks: there may be other containers that wait for him.
func remove(ctx context.Context, label string, kinds ...string) error {
	if strings.HasPrefix(label, passing) {
		kinds = []string{"point"}
	} else if len(kinds) == 0 {
		kinds = []string{"port", "machine", "disk"}
	}
	var errs []error
	order := func(what ...string) {
		ctx, enough := context.WithTimeout(ctx, time.Minute)
		defer enough()
		errs = append(errs, vx(ctx, nil, what...))
	}
	for _, kind := range kinds {
		soon, enough := context.WithTimeout(ctx, silence)
		all, err := list(soon, kind, label)
		enough()
		errs = append(errs, err)
		if errors.Is(soon.Err(), context.DeadlineExceeded) {
			return errors.Join(errs...)
		}
		for _, x := range all {
			switch kind {
			case "port":
				order("port", "release", x.ID)
			case "machine":
				if err := stop(ctx, x.ID); err != nil {
					return errors.Join(append(errs, err)...) // and its disks are still in use
				}
				order("machine", "remove", x.ID)
			case "disk", "point":
				order(kind, "remove", x.ID)
			}
		}
	}
	return errors.Join(errs...)
}

// stop ends a machine at once. If virtax's storage pool is full, that does not happen before there is room again.
func stop(ctx context.Context, id string) error {
	limited, cancel := context.WithTimeoutCause(ctx, time.Minute, fmt.Errorf("virtax did not stop machine %s within a minute", id))
	defer cancel()
	vx(limited, nil, "machine", "stop", id, "--force", "--wait") // it may have stopped already
	return context.Cause(limited)
}

// abandon removes what was made in virtax and is not needed after all. What cannot be removed now is noted, for Tidy.
func abandon(ctx context.Context, label string) error {
	err := remove(context.WithoutCancel(ctx), label)
	if err == nil {
		made(label)
		return nil
	}
	if err := note(label, ""); err != nil {
		return err
	}
	return fmt.Errorf("something is left over in virtax, and transplant recover removes it once that is possible: %w", err)
}

// making notes that this process is about to make something in virtax that nobody can find by a name before it is complete. If it is
// killed, Tidy removes what has that label. made ends that.
func making(label string) error {
	return note(label, fmt.Sprintf("%d %s", os.Getpid(), Started(os.Getpid())))
}

// onlyPorts comes before a label if the rest that has it is to stay.
const onlyPorts = "ports:"

func made(label string) { os.Remove(filepath.Join(journals, "left", label)) }

func note(label, maker string) error {
	dir := filepath.Join(journals, "left")
	return errors.Join(os.MkdirAll(dir, 0o700), writeSafely(filepath.Join(dir, label), []byte(maker)))
}

// Tidy ends what somebody else could not end, or was killed before.
func Tidy(ctx context.Context, say func(string, ...any)) error {
	errs := []error{online(ctx, say)}
	notes, _ := filepath.Glob(filepath.Join(journals, "left", "*"))
	for _, note := range notes {
		raw, err := os.ReadFile(note)
		if err != nil || strings.HasSuffix(note, ".new") {
			continue // it is complete by now
		}
		pid, since, _ := strings.Cut(string(raw), " ")
		if n, _ := strconv.Atoi(pid); n > 0 && Started(n) == since {
			continue // somebody is about to make it
		}
		if _, err := os.Stat(note); err != nil {
			continue // its maker completed it, and ended after that
		}
		label, kinds := filepath.Base(note), []string(nil)
		if l, only := strings.CutPrefix(label, onlyPorts); only {
			label, kinds = l, []string{"port"}
		}
		if err := remove(ctx, label, kinds...); err != nil {
			errs = append(errs, err)
			continue
		}
		say("what was left over in virtax of something that failed is gone now")
		if err := os.Remove(note); !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type Fork struct {
	Name    string            `json:"name"`
	Machine string            `json:"machine"`
	Address string            `json:"address"`
	Ports   map[string]string `json:"ports"` // of the container, and where this host reaches each
	MS      float64           `json:"ms,omitempty"`
}

// Copies makes forks of a container: each a machine of its own, with the same processes and the same memory, that goes its
// own way from then on. One that is still in Docker stays there, and stands still for as long as it would for a move.
func Copies(ctx context.Context, o Options, from string, count int) ([]Fork, error) {
	alone, err := claim(filepath.Join(journals, "forks"), 10*time.Minute) // two at once would choose the same names
	if err != nil {
		return nil, err
	}
	defer alone.Close()
	j, held, err := find(ctx, o.Container)
	if errors.Is(err, errNotMoved) {
		if from != "" {
			return nil, fmt.Errorf("%s: %w, so it has no points", o.Container, errNotMoved)
		}
		return outOfDocker(ctx, o, count)
	}
	if err != nil {
		return nil, err
	}
	defer held.Close()
	if from == "" {
		alone, err := j.room(ctx, 30*time.Second)
		if err != nil {
			return nil, err
		}
		defer alone.Close()
		var usual time.Duration
		if j.Asleep == nil {
			for range 3 { // the first one may have been unlucky
				if took, err := j.answer(ctx); err == nil && (usual == 0 || took < usual) {
					usual = took
				}
			}
		}
		label := passing + newToken()[:16]
		if err := making(label); err != nil {
			return nil, err
		}
		defer abandon(ctx, label)
		p, err := j.capture(ctx, "for-a-fork-#", label)
		if err != nil {
			return nil, err
		}
		held.Close() // from here on somebody may need it, if it sleeps
		if err := p.written(ctx, 10*time.Minute); err != nil {
			return nil, err
		}
		alone.Close()
		from = p.ID
		if j.Asleep == nil {
			if took, calm := j.calm(ctx, usual); calm {
				o.Say("%s answers as before, %.1f s after the point", j.Container.Name, took.Seconds())
			} else {
				o.Say("%s is still slower than before, %.1f s after the point. It gets the forks beside it all the same", j.Container.Name, took.Seconds())
			}
		}
	}
	p, err := j.point(ctx, from)
	if err != nil {
		return nil, err
	}
	held.Close() // the forks take a while, and if the container sleeps, somebody may need it meanwhile
	names, err := forkNames(ctx, j.Container.ID, j.Container.Name, o.Machine, count)
	if err != nil {
		return nil, err
	}
	return copies(ctx, &j.Container, j.Machine, p, names, o)
}

// outOfDocker copies the container into a machine, as a move does, and lets both go on. More forks come out of the first.
func outOfDocker(ctx context.Context, o Options, count int) ([]Fork, error) {
	i, err := inspect(ctx, o.Container)
	if err != nil {
		return nil, err
	}
	names, err := forkNames(ctx, i.ID, strings.TrimPrefix(i.Name, "/"), o.Machine, count)
	if err != nil {
		return nil, err
	}
	began, say := time.Now(), o.Say
	o.Fork, o.Machine = true, names[0]
	r, err := Move(ctx, o)
	if err != nil {
		return nil, err
	}
	r.Fork.MS = ms(time.Since(began))
	forks := []Fork{*r.Fork}
	say("%s: the same memory and processes, in machine %s, after %.1f s. %s", r.Fork.Name, r.Fork.Machine, r.Fork.MS/1000, r.Fork.reach())
	say("%s goes on in Docker. It stood still for %.0f ms", o.Container, r.HeldMS)
	if count == 1 {
		return forks, nil
	}
	var p thing
	label := passing + newToken()[:16]
	if err := making(label); err != nil {
		return forks, err
	}
	defer abandon(ctx, label)
	alone, err := toWrite(ctx, r.Fork.Machine, 30*time.Second)
	if err != nil {
		return forks, fmt.Errorf("only the first fork was made: %w", err)
	}
	defer alone.Close()
	if err := vx(ctx, &p, "machine", "capture", r.Fork.Machine, "--name", "for-a-fork", "--label", of(r.container.ID), "--label", label); err != nil {
		return forks, err
	}
	if err := (&Point{ID: p.ID, Name: "of the first fork"}).written(ctx, 10*time.Minute); err != nil {
		return forks, err
	}
	alone.Close()
	more, err := copies(ctx, r.container, r.by, &p, names[1:], o)
	return append(forks, more...), err
}

// A fork wakes up with the original's tunnel to this host. From its first moment on, virtax lets nothing out of it that goes
// there. That holds whatever happens in the machine. On a virtax worker the rule is not needed: no machine opens anything to one.
func copies(ctx context.Context, c *container, by machine, p *thing, names []string, o Options) ([]Fork, error) {
	_, port, err := net.SplitHostPort(by.Tunnel)
	if err != nil {
		return nil, err
	}
	egress, err := p.egress(fmt.Sprintf("deny %s/32 udp %s", by.Host, port))
	if err != nil {
		return nil, err
	}
	if o.NoInternet {
		egress = []string{"--egress", "eth0=none"}
	}
	type result struct {
		fork *Fork
		err  error
	}
	results := make([]chan result, len(names))
	for i, name := range names {
		results[i] = make(chan result, 1)
		go func() {
			began, mark := time.Now(), newToken()[:16]
			var x *machine
			var f *Fork
			err := making("transplant-fork=" + mark)
			if err == nil {
				x, err = carryOn(ctx, p, name, "", egress, of(c.ID), "transplant-fork="+mark)
			}
			if err == nil {
				f, err = open(ctx, c, by, x, mark)
			}
			if err != nil {
				err = errors.Join(fmt.Errorf("%s: %w", name, err), abandon(ctx, "transplant-fork="+mark))
			} else {
				made("transplant-fork=" + mark)
				f.MS = ms(time.Since(began))
			}
			results[i] <- result{f, err}
		}()
	}
	var forks []Fork
	var errs []error
	for _, r := range results {
		r := <-r
		if errs = append(errs, r.err); r.err == nil {
			forks = append(forks, *r.fork)
			o.Say("%s: the same memory and processes, in machine %s, after %.1f s. %s", r.fork.Name, r.fork.Machine, r.fork.MS/1000, r.fork.reach())
		}
	}
	return forks, errors.Join(errs...)
}

func (f Fork) reach() string {
	if len(f.Ports) == 0 {
		return "It publishes no port"
	}
	var all []string
	for port, at := range f.Ports {
		all = append(all, fmt.Sprintf("Port %s: %s", port, at))
	}
	slices.Sort(all)
	return strings.Join(all, ", ")
}

func forkNames(ctx context.Context, id, container, name string, count int) ([]string, error) {
	all, err := list(ctx, "machine", of(id))
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for _, m := range all {
		taken[m.Name] = true
	}
	if name != "" && count == 1 {
		if taken[name] {
			return nil, fmt.Errorf("there is a fork %s already", name)
		}
		return []string{name}, nil
	}
	if name == "" {
		name = container + "-fork"
	}
	var names []string
	for n := 1; len(names) < count; n++ {
		if next := fmt.Sprintf("%s-%d", name, n); !taken[next] {
			names = append(names, next)
		}
	}
	return names, nil
}

// open finds out how this host reaches a fork's ports, and waits until the fork answers there. A virtax worker has a route
// to it. Another host takes public ports, which let in nobody else, as it did for the machine by, that it reaches already.
func open(ctx context.Context, c *container, by machine, x *machine, mark string) (*Fork, error) {
	f := &Fork{Name: x.Name, Machine: x.ID, Address: x.Address, Ports: map[string]string{}}
	for _, port := range c.Ports {
		at := fmt.Sprintf("%s:%d", x.Address, port)
		if !by.near() {
			var p thing
			if err := vx(ctx, &p, "port", "allocate", by.Range, "tcp", "--name", x.Name, "--label", "transplant-fork="+mark, "--label", of(c.ID),
				"--from", by.Host+"/32", "--to", fmt.Sprintf("%s:eth0:%d", x.ID, port)); err != nil {
				return nil, err
			}
			at = fmt.Sprintf("%s:%d", p.Address, p.Port)
		}
		f.Ports[fmt.Sprint(port)] = at
	}
	return f, f.answers(ctx)
}

// Drop removes forks and points of a container by their names.
func Drop(ctx context.Context, container string, names []string, say func(string, ...any)) error {
	id, err := identify(ctx, container)
	if err != nil {
		return err
	}
	machines, err := list(ctx, "machine", of(id))
	if err != nil {
		return err
	}
	points, err := list(ctx, "point", of(id))
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		found := false
		for _, m := range machines {
			if mark := m.Labels["transplant-fork"]; m.Name == name && mark != "" {
				found = true
				if err := remove(ctx, "transplant-fork="+mark); err != nil {
					errs = append(errs, err)
				} else {
					say("the fork %s is gone", name)
				}
			}
		}
		for _, p := range points {
			if p.Name == name {
				found = true
				if err := dropPoint(ctx, id, p.ID); errors.Is(err, errNeeded) {
					errs = append(errs, fmt.Errorf("%s is on its way back to a point, and needs %s for that. First: transplant recover", container, name))
				} else if err != nil {
					errs = append(errs, err)
				} else {
					say("the point %s is gone", name)
				}
			}
		}
		if !found {
			errs = append(errs, fmt.Errorf("%s has no fork and no point %s", container, name))
		}
	}
	return errors.Join(errs...)
}

var errNeeded = errors.New("somebody needs it")

// dropPoint removes a point of the container id, unless that is on its way back to it, or sets out meanwhile. After its machine
// is gone, there is nothing else left of it. It has the container for no longer than that takes: if it sleeps, somebody may
// need it.
func dropPoint(ctx context.Context, id, point string) error {
	for _, dir := range Journals() {
		if j, err := readJournal(dir); err != nil || j.Container.ID != id {
			continue
		}
		held, err := lock(dir, 10*time.Second)
		if err != nil {
			return err
		}
		defer held.Close()
		if j, err := readJournal(dir); err != nil {
			return err
		} else if j.Back != nil && (point == j.Back.Point || point == j.Back.Safe) {
			return errNeeded
		}
	}
	limited, cancel := context.WithTimeoutCause(ctx, time.Minute, errors.New("virtax did not remove the point within a minute"))
	defer cancel()
	err := vx(limited, nil, "point", "remove", point)
	if limited.Err() != nil {
		err = context.Cause(limited)
	}
	return err
}

// forksOf lists the forks of a container.
func forksOf(ctx context.Context, id string) ([]Fork, error) {
	machines, err := list(ctx, "machine", of(id))
	if err != nil {
		return nil, err
	}
	ports, err := list(ctx, "port", of(id))
	var forks []Fork
	for _, m := range machines {
		mark := m.Labels["transplant-fork"]
		if mark == "" {
			continue
		}
		f := Fork{Name: m.Name, Machine: m.ID, Address: m.address(), Ports: map[string]string{}}
		for _, p := range ports {
			if p.Labels["transplant-fork"] == mark {
				f.Ports[fmt.Sprint(p.To.Port)] = fmt.Sprintf("%s:%d", p.Address, p.Port)
			}
		}
		forks = append(forks, f)
	}
	return forks, err
}

// back is what somebody else needs to end a way back to a point that was cut off.
type back struct {
	Point string           // where it goes
	Let   []string         // what the machine may send out now, which whoever set it may have changed since that point
	Left  string           // the machine that it goes on without
	Safe  string           // a point of the moment before, with all that anybody was told until then
	Now   []tcp.Connection // how far its connections had come by then, if the machine could say
	Not   string           `json:",omitempty"` // why it could not go there, and went on from Safe

	Settled bool `json:",omitempty"` // it is where it goes on from now on. What is left to do is to let it speak
}

// from is the label of a machine that a way back made. It says which point it is from.
const from = "transplant-from"

// Back takes a container that has moved back to a point, behind the address that its clients know. All that happened since is
// taken back in the container, but not at the other end of its connections. So one on which something was said since then
// cannot go on, and both ends are told so. The others go on. The moment before is kept as a point too.
func Back(ctx context.Context, container, name string, say func(string, ...any)) error {
	j, held, err := find(ctx, container)
	if err != nil {
		return err
	}
	defer held.Close()
	p, err := j.point(ctx, name)
	if err != nil {
		return err
	}
	if j.Asleep != nil {
		if err := j.wake(ctx); err != nil {
			return err
		}
	}
	var now thing
	if err := vx(ctx, &now, "machine", "get", j.Machine.ID); err != nil {
		return err
	}
	let, err := now.egress()
	if err != nil {
		return err
	}
	alone, err := j.room(ctx, 30*time.Second) // for the point of the moment before
	if err != nil {
		return err
	}
	defer alone.Close()
	b := &back{Point: p.ID, Let: let, Left: j.Machine.ID}
	j.Back, j.Shut = b, true
	if err := j.write(); err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx) // from here on it has to end one way or the other
	began := time.Now()
	c := &j.Container
	die("still", "before")
	if err := c.hush(ctx); err != nil {
		return errors.Join(err, j.stay(ctx))
	}
	if err := j.Machine.client().Call(ctx, "shut", struct{}{}, nil); err != nil { // the gate does not hold those who come straight there
		return errors.Join(err, j.stay(ctx))
	}
	if err := j.Machine.client().Call(ctx, "connections", struct{}{}, &b.Now); err != nil {
		say("the machine cannot say how far its connections have come, so all of them end: %v", err)
	}
	// Only now, when nobody can be told any more that something was done: this point has to hold all that anybody was told.
	kept, err := j.capture(ctx, "before-back-#")
	if err == nil {
		err = kept.written(ctx, 2*time.Minute)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("%s goes on as it is, because the moment before cannot be kept: %w", container, err), j.stay(ctx))
	}
	alone.Close()
	b.Safe = kept.ID
	say("kept as %s, in case this was a mistake", kept.Name)
	if err := j.write(); err != nil {
		return errors.Join(err, j.stay(ctx))
	}
	die("still", "after")
	on, err := j.goBack(ctx, say)
	for try := 1; err != nil && !errors.Is(err, errNotBack) && try < 5; try++ {
		say("this did not go through, and is tried again: %v", err)
		time.Sleep(time.Duration(try) * time.Second)
		on, err = j.goBack(ctx, say)
	}
	if errors.Is(err, errNotBack) {
		return fmt.Errorf("%s: %w", container, err)
	} else if err != nil && b.Settled {
		return fmt.Errorf("%s is back at %s, but this did not end as it should: %w. Run: transplant recover", container, p.Name, err)
	} else if err != nil {
		return fmt.Errorf("%s is quiet, on its way back: %w. Run: transplant recover", container, err)
	}
	told := ""
	if over := len(b.Now) - on; over > 0 {
		told = fmt.Sprintf(". Told to connect again, because something was said since: the clients of %d", over)
	}
	say("back at %s, taken %s: %s, after %.1f s. Still open: %s%s", p.Name, age(p.Made), c.Name, time.Since(began).Seconds(), connections(on), told)
	return nil
}

func age(made string) string {
	at, err := time.Parse(time.RFC3339, made)
	if err != nil {
		return "at " + made
	}
	return time.Since(at).Round(time.Second).String() + " ago"
}

var errNotBack = errors.New("the machine could not carry on from that point. It goes on as it was before")

// goBack does what a way back needs once the gate is closed. It may be repeated after it was cut off anywhere.
func (j *journal) goBack(ctx context.Context, say func(string, ...any)) (int, error) {
	x, b := &j.Machine, j.Back
	if b.Settled { // and clients may have talked with it since
		return 0, j.speakBack(ctx, say)
	}
	ours, err := list(ctx, "machine", x.label())
	if err != nil {
		return 0, err
	}
	next, to := "", []string{b.Point, b.Safe}
	for _, m := range ours {
		switch {
		case m.ID != b.Left && m.Labels[from] == b.Safe: // made by one who was cut off when it was on its way to the second already
			next, to = m.ID, to[1:]
		case m.ID != b.Left && b.Not == "" && next == "":
			next = m.ID
		default: // the one that it goes on without, or one that could not carry on from the point
			if err := scrap(ctx, m.ID); err != nil {
				return 0, err
			}
		}
	}
	die("removed", "after")
	if next == "" {
		if err := remove(ctx, x.label(), "disk"); err != nil { // a copy that was never used
			return 0, err
		}
		if b.Not != "" {
			b.Not = ""
			if err := j.write(); err != nil {
				return 0, err
			}
		}
	}
	var on []tcp.Connection
	for _, id := range to {
		if on, err = j.goTo(ctx, id, next); err == nil {
			break
		}
		// The next one is for when it cannot go on from there. That virtax does not answer now is no reason, nor that this ends. And
		// what it leaves behind would be taken for a machine that goes on.
		if errors.Is(err, errSlow) {
			return 0, err
		}
		if left, lerr := list(ctx, "machine", x.label()); lerr != nil || len(left) > 0 {
			return 0, errors.Join(err, lerr)
		}
		next = ""
		if id == b.Point {
			b.Not = err.Error()
			if err := j.write(); err != nil {
				return 0, err
			}
		}
	}
	if err != nil {
		return 0, err
	}
	die("settled", "after")
	// This host speaks for the container once more: whoever talked with it since the point is told that this is over.
	var ends []tcp.Segment
	for _, c := range b.Now {
		if !slices.ContainsFunc(on, c.Same) {
			ends = append(ends, c.Resets()...)
		}
	}
	if err := tcp.Send(ends...); err != nil {
		say("some clients were not told that their connection is over, and find out by themselves: %v", err)
	}
	if j.Container.Names != nil { // the machine remembers those of that time
		if err := x.client().Call(ctx, "names", j.Container.Names, nil); err != nil {
			return 0, err
		}
	}
	b.Settled = true
	if err := j.write(); err != nil {
		b.Settled = false // whoever goes on here has to know what whoever goes on after a restart would
		return 0, err
	}
	die("said", "after")
	return len(on), j.speakBack(ctx, say)
}

// speakBack ends a way back: the container is heard again, first by way of this host, and then by whoever comes straight to it.
func (j *journal) speakBack(ctx context.Context, say func(string, ...any)) error {
	if err := j.Container.speakAgain(ctx); err != nil {
		return err
	}
	die("spoke", "after")
	b, slept := j.Back, j.Asleep
	j.Back, j.Asleep, j.Shut = nil, nil, true
	if err := j.write(); err != nil {
		j.Back, j.Asleep = b, slept
		return err
	}
	if err := j.letIn(ctx); err != nil {
		say("%v", err)
	}
	if b.Not != "" {
		return fmt.Errorf("%w: %s", errNotBack, b.Not)
	}
	return nil
}

// goTo lets the container carry on from a point, in the machine next if that was made already. If it does not come up,
// nothing of that machine is left.
func (j *journal) goTo(ctx context.Context, point, next string) (on []tcp.Connection, err error) {
	x := &j.Machine
	if next != "" {
		err = errors.Join((&machine{ID: next}).started(ctx), j.signRest(ctx))
	} else {
		var p thing
		if err := vx(ctx, &p, "point", "get", point); err != nil {
			return nil, err
		}
		made, err := carryOn(ctx, &p, x.Name, x.Address, j.Back.Let, x.label(), of(j.Container.ID), from+"="+point)
		if err != nil {
			return nil, err
		}
		next = made.ID
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, scrap(ctx, next))
		}
	}()
	if err != nil {
		return nil, err
	}
	die("made", "after")
	ports, err := list(ctx, "port", x.label())
	if err != nil {
		return nil, err
	}
	for _, p := range ports { // with the machine, virtax forgot where they lead. See reachable
		to := p.Port
		if p.Protocol == "tcp" {
			to = wire.Port
		}
		if err := vx(ctx, nil, "port", "route", p.ID, "--to", fmt.Sprintf("%s:eth0:%d", next, to)); err != nil {
			return nil, err
		}
	}
	x.ID = next
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if err = x.client().Call(ctx, "settle", j.Back.Now, &on); err == nil {
			break
		} else if time.Now().After(end) {
			return nil, err
		}
	}
	doors, err := j.Container.doors(ctx) // the same for the container's own addresses. The machine still lets nobody in there: see letIn
	if err != nil {
		return nil, err
	}
	for port, p := range doors {
		if err := vx(ctx, nil, "port", "route", p.ID, "--to", fmt.Sprintf("%s:eth0:%d", next, port)); err != nil {
			return nil, err
		}
	}
	return on, nil
}

// signRest does it for those that somebody made who was cut off before he could.
func (j *journal) signRest(ctx context.Context) error {
	for _, kind := range []string{"disk", "machine"} {
		all, err := list(ctx, kind, j.Machine.label())
		if err != nil {
			return err
		}
		for _, x := range all {
			var labels []string
			for name, value := range x.Labels {
				labels = append(labels, name+"="+value)
			}
			if x.Labels[itsOwn] == "" {
				if err := sign(ctx, kind, x.ID, labels...); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// scrap removes a machine and the disk that it was made with.
func scrap(ctx context.Context, id string) error {
	if err := stop(ctx, id); err != nil {
		return err
	}
	return vx(ctx, nil, "machine", "remove", id, "--disks", "boot")
}

// stay gives up a way back whose machine still runs, or a leave before it was decided.
func (j *journal) stay(ctx context.Context) error {
	if err := j.Container.speakAgain(ctx); err != nil {
		return err
	}
	j.Back, j.Leaving, j.Ended = nil, "", nil
	return errors.Join(j.write(), j.letIn(ctx))
}

// letIn makes the machine answer again to those who come straight there, if it was told not to: at the ports that have an address
// now, whatever it knew of that at the point that it is from. The watcher tries again.
func (j *journal) letIn(ctx context.Context) error {
	if !j.Shut {
		return nil
	}
	doors, err := j.Container.doors(ctx)
	if err == nil {
		err = j.Machine.client().Call(ctx, "only", slices.AppendSeq([]int{}, maps.Keys(doors)), nil)
	}
	if err != nil {
		return fmt.Errorf("those who come straight to the machine of %s are not let in yet. Run: transplant recover: %w", j.Container.Name, err)
	}
	j.Shut = false
	return j.write()
}

// goOnBack ends a way back that was cut off. If the machine is still there, it has not gone back yet, and does not. Before the
// moment before was kept, nobody has touched the machine, whatever virtax can say of it now.
func (j *journal) goOnBack(ctx context.Context, say func(string, ...any)) error {
	var now struct{ Phase string }
	if j.Back.Safe == "" || j.Machine.ID == j.Back.Left && vx(ctx, &now, "machine", "get", j.Back.Left) == nil && now.Phase == "running" {
		say("%s: it had not gone back to the point yet, and goes on as it is", j.Container.Name)
		return j.stay(ctx)
	}
	say("%s: it goes on back to the point", j.Container.Name)
	_, err := j.goBack(ctx, say)
	return err
}

// answers waits until a fork can be used. That its ports take a connection does not say so: its kernel does that at once, and then the
// client waits until the fork has found that it is one, and has a network of its own. That it has is the last thing that it saves.
// Nobody else stands still for this, so on a slow server a fork may take its time, but not when its machine has ended.
func (f *Fork) answers(ctx context.Context) error {
	end, look := time.Now().Add(90*time.Second), time.Now().Add(5*time.Second)
	until := func(what string, try func() error) error {
		for ; ; time.Sleep(20 * time.Millisecond) {
			err := try()
			if err == nil {
				return nil
			}
			if time.Now().After(look) {
				if (machine{ID: f.Machine}).down(ctx) {
					return fmt.Errorf("its machine ended before %s", what)
				}
				look = time.Now().Add(5 * time.Second)
			}
			if ctx.Err() != nil || time.Now().After(end) {
				return fmt.Errorf("it took too long until %s: %w", what, err)
			}
		}
	}
	err := until("it had a network of its own", func() error {
		limited, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		raw, err := run.Out(limited, "vx", "machine", "fs", "read", f.Machine, "/var/lib/transplant/state.json")
		if err != nil {
			return err
		}
		var now struct {
			Fork    bool
			Machine string
		}
		if err := json.Unmarshal([]byte(raw), &now); err != nil {
			return err
		}
		if !now.Fork || now.Machine != f.Address {
			return errors.New("it still takes itself for the original")
		}
		return nil
	})
	for port, at := range f.Ports {
		if err == nil {
			err = until("its port "+port+" answered at "+at, func() error {
				conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp4", at)
				if err == nil {
					conn.Close()
				}
				return err
			})
		}
	}
	if err != nil { // its machine is removed now, and with it what it had to say
		limited, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if said, _ := run.Out(limited, "vx", "machine", "logs", f.Machine, "--tail", "5"); said != "" {
			err = fmt.Errorf("%w. The last that its machine said: %s", err, said)
		}
	}
	return err
}
