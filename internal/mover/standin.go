package mover

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// After a move the original stays in Docker, paused. So Docker keeps its address for it, tells its neighbours its name, and
// leads its ports there. When Docker or this host starts again, that is over: the original does not run any more, its ports
// are closed, its name is unknown, and the first neighbour that starts gets its address.
//
// Then a stand-in takes its place: a container that does nothing, with the same address, names and ports. Docker makes its
// own rules for it, among those of the administrator. The gate gives the packets to the machine, as before, and drops all that
// the stand-in might say. Docker does not start it by itself, because the gate has to be there first.
const standInImage = "transplant-stand-in"

func (c *container) standInName() string { return "transplant-" + c.short() }

// binding is a port of this host that Docker leads to a container (docker run -p).
type binding struct{ HostIp, HostPort string }

// StandIn is all that a stand-in does.
func StandIn() error {
	end := make(chan os.Signal, 1)
	signal.Notify(end, syscall.SIGTERM, syscall.SIGINT)
	<-end
	return nil
}

func (c *container) sameAddresses(i *inspected) bool {
	return !slices.ContainsFunc(c.Links, func(l link) bool { return i.on(l.Network).IPAddress != l.ip() })
}

// standIn makes sure that a stand-in is there, once the original does not run any more.
func (c *container) standIn(ctx context.Context, say func(string, ...any)) error {
	if len(c.Links) == 0 {
		return nil
	}
	i, err := inspect(ctx, c.standInName())
	if err != nil && !errors.Is(err, errNotThere) {
		return err
	}
	there := i.State.Running && c.sameAddresses(i)
	if there && (len(c.Opened) == 0 || len(i.HostConfig.PortBindings) > 0) {
		return nil
	}
	// Whoever makes a stack with a new network may be about to start another container in this one's place, and that has to find the
	// ports free, or docker compose does not start the rest either. So the ports wait until it has come and gone.
	awaited, err := c.awaited(ctx)
	if err != nil || awaited && there {
		return err
	}
	if there { // and does its work but for the ports, so it is made again only if they can be had
		if err := taken(c.Opened); err != nil {
			return fmt.Errorf("its ports stay closed for now: %w", err)
		}
	}
	if err := discard(ctx, c.standInName()); err != nil {
		return err
	}
	image, err := makeImage(ctx)
	if err != nil {
		return fmt.Errorf("the image of its stand-in: %w", err)
	}
	for _, l := range c.Links {
		again, err := c.takeAddress(ctx, l, say)
		defer again() // whoever had it comes back after the stand-in has it
		if err != nil {
			return err
		}
	}
	ports := c.Opened
	if awaited {
		ports = nil
	}
	closed := c.takePlace(ctx, image, ports)
	if closed != nil && len(ports) > 0 {
		closed = fmt.Errorf("its ports stay closed for now: %w", closed)
		if err := c.takePlace(ctx, image, nil); err != nil {
			return errors.Join(closed, err)
		}
	}
	if closed == nil || len(ports) > 0 {
		say("%s: in Docker the container %s keeps its address, names and ports from now on", c.Name, c.standInName())
	}
	return closed
}

// taken fails if somebody has one of these ports of this host, or it is at an address that this host does not have now.
func taken(ports map[string][]binding) error {
	for port, at := range ports {
		for _, b := range at {
			var has io.Closer
			var err error
			if where := net.JoinHostPort(b.HostIp, b.HostPort); strings.HasSuffix(port, "/udp") {
				has, err = net.ListenPacket("udp", where)
			} else if strings.HasSuffix(port, "/tcp") {
				has, err = net.Listen("tcp", where)
			}
			if errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, syscall.EADDRNOTAVAIL) {
				return err
			}
			if err == nil && has != nil {
				has.Close()
			}
		}
	}
	return nil
}

// awaited says whether docker compose has just made one of its networks, and has not had the time to start its stack. It fails if one
// is not there, so that nobody is taken off the others for nothing.
func (c *container) awaited(ctx context.Context) (bool, error) {
	var newest time.Time
	for _, l := range c.Links {
		var network struct{ Created time.Time }
		if err := engine(ctx, "GET", "/networks/"+l.Network, nil, &network); err != nil {
			return false, fmt.Errorf("its network %s: %w", l.Network, err)
		}
		if network.Created.After(newest) && l.Network != "bridge" {
			newest = network.Created
		}
	}
	came, _ := shutOutAt.Load(c.ID)
	last, _ := came.(time.Time)
	return c.Service != "" && time.Since(newest) < 30*time.Second && last.Before(newest) && Watched(), nil
}

// takeAddress takes a container's address on one network from whoever got it from Docker meanwhile, and says how to connect
// that one again. It gets another address then, as it might with every restart.
func (c *container) takeAddress(ctx context.Context, l link, say func(string, ...any)) (again func(), err error) {
	again = func() {}
	var network struct {
		Containers map[string]struct{ IPv4Address string }
	}
	if err := engine(ctx, "GET", "/networks/"+l.Network, nil, &network); err != nil {
		return again, fmt.Errorf("its network %s: %w", l.Network, err)
	}
	for id, at := range network.Containers {
		if ip, _, _ := strings.Cut(at.IPv4Address, "/"); ip != l.ip() || id == c.ID {
			continue
		}
		i, err := inspect(ctx, id)
		if err != nil {
			return again, err
		}
		if of := c.whosePlace(ctx, i); of != nil { // it has just come, and does not come back
			return again, of.shutOut(ctx, i, "somebody made another container in its place, "+strings.TrimPrefix(i.Name, "/"), say)
		}
		end, name := i.on(l.Network), strings.TrimPrefix(i.Name, "/")
		if end.IPAMConfig != nil && end.IPAMConfig.IPv4Address != "" {
			return again, fmt.Errorf("the container %s has its address %s, and asks for it by its own settings", name, l.ip())
		}
		// Nothing may keep it off its network, not even the end of this program. So it is written down first.
		off := offline{Container: id, Name: name, Network: l.Network, By: os.Getpid(), Since: started(os.Getpid()),
			Settings: map[string]any{"Aliases": end.Aliases, "Links": end.Links, "DriverOpts": end.DriverOpts, "GwPriority": end.GwPriority}}
		if err := off.write(); err != nil {
			return again, err
		}
		die("neighbour", "before")
		if err := engine(ctx, "POST", "/networks/"+l.Network+"/disconnect", map[string]any{"Container": id}, nil); err != nil {
			if !errors.Is(err, errRefused) && !errors.Is(err, errNotThere) {
				off.By = 0 // Docker may do it all the same. So the note stays, and the watcher goes by that
				return again, errors.Join(err, off.write())
			}
			return again, errors.Join(err, os.Remove(off.note()))
		}
		die("neighbour", "after")
		return func() {
			if _, err := off.end(context.WithoutCancel(ctx), true); err != nil {
				off.By = 0 // so that the watcher tries again
				off.write()
				say("%s is off its network. Run: docker network connect %s %s. %v", name, l.Network, name, err)
			} else {
				say("%s had got the address of %s from Docker, %s, and has another one now", name, c.Name, l.ip())
			}
		}, nil
	}
	return again, nil
}

// offline is a container that is off one of its networks for a moment.
type offline struct {
	Container, Name, Network string
	Settings                 map[string]any
	By                       int // who does it, and will end it
	Since                    string
}

func (o *offline) note() string {
	return filepath.Join(journals, "offline", o.Container[:12]+"-"+o.Network)
}

func (o *offline) write() error {
	raw, err := json.Marshal(o)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(o.note()), 0o700); err != nil {
		return err
	}
	return writeSafely(o.note(), raw)
}

// end connects it again. It may be repeated. Unless it is sure that Docker has taken it off by now, one that is still connected may be
// taken off yet, so the note stays.
func (o *offline) end(ctx context.Context, sure bool) (back bool, err error) {
	i, err := inspect(ctx, o.Container)
	if err == nil && i.on(o.Network).NetworkID != "" && !sure {
		return false, nil
	} else if err == nil && i.on(o.Network).NetworkID == "" {
		back, err = true, engine(ctx, "POST", "/networks/"+o.Network+"/connect", map[string]any{"Container": o.Container, "EndpointConfig": o.Settings}, nil)
	}
	if err != nil && !errors.Is(err, errNotThere) {
		return false, err
	}
	return back && err == nil, os.Remove(o.note())
}

// online connects those again that somebody left off their network who was killed in between.
func online(ctx context.Context, say func(string, ...any)) error {
	notes, _ := filepath.Glob(filepath.Join(journals, "offline", "*"))
	var errs []error
	for _, note := range notes {
		var o offline
		if raw, err := os.ReadFile(note); err != nil || json.Unmarshal(raw, &o) != nil || len(o.Container) < 12 || o.Since == started(o.By) {
			continue
		}
		written, err := os.Stat(note)
		if err != nil {
			continue
		}
		back, err := o.end(ctx, time.Since(written.ModTime()) > 5*time.Minute)
		if back {
			say("%s is on its network %s again", o.Name, o.Network)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// takePlace starts the stand-in where the original was.
func (c *container) takePlace(ctx context.Context, image string, ports map[string][]binding) error {
	for _, l := range c.Links {
		if l.Network != "bridge" {
			continue
		}
		// On Docker's own bridge nobody can ask for an address: each container gets the lowest that is free. So others hold
		// those that are lower, until the stand-in has the right one.
		for n := range 100 {
			name := fmt.Sprintf("%s-%d", c.standInName(), n)
			i, err := start(ctx, name, map[string]any{"Image": image, "HostConfig": map[string]any{"NetworkMode": l.Network}}, nil)
			defer discard(context.WithoutCancel(ctx), name)
			if err != nil {
				return err
			}
			if i.on(l.Network).IPAddress == l.ip() {
				if err := discard(ctx, name); err != nil {
					return err
				}
				break
			}
		}
	}
	exposed := map[string]struct{}{}
	for port := range ports {
		exposed[port] = struct{}{}
	}
	i, err := start(ctx, c.standInName(), map[string]any{
		"Image": image, "ExposedPorts": exposed,
		"HostConfig":       map[string]any{"NetworkMode": c.Links[0].Network, "PortBindings": ports, "Sysctls": map[string]string{"net.ipv4.conf.all.arp_ignore": "8"}},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{c.Links[0].Network: c.Links[0].place()}},
	}, c.Links[1:])
	if err == nil && !c.sameAddresses(i) {
		err = errors.New("its address cannot be had from Docker")
	}
	if err != nil {
		err = errors.Join(err, discard(context.WithoutCancel(ctx), c.standInName()))
	}
	return err
}

func start(ctx context.Context, name string, settings map[string]any, more []link) (*inspected, error) {
	var made struct{ ID string }
	if err := engine(ctx, "POST", "/containers/create?name="+url.QueryEscape(name), settings, &made); err != nil {
		return nil, err
	}
	for _, l := range more {
		if err := engine(ctx, "POST", "/networks/"+l.Network+"/connect", map[string]any{"Container": made.ID, "EndpointConfig": l.place()}, nil); err != nil {
			return nil, err
		}
	}
	if err := engine(ctx, "POST", "/containers/"+made.ID+"/start", nil, nil); err != nil {
		return nil, err
	}
	return inspect(ctx, made.ID)
}

// place is what a container has to ask for on this network to be found there as the original was.
func (l link) place() map[string]any {
	if l.Network == "bridge" { // which knows no names either
		return map[string]any{}
	}
	return map[string]any{"IPAMConfig": map[string]string{"IPv4Address": l.ip()}, "Aliases": l.Names}
}

// makeImage makes the stand-in's image, which holds this program and nothing else, unless it is there.
func makeImage(ctx context.Context) (string, error) {
	self, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(self)
	tag := hex.EncodeToString(sum[:6])
	name := standInImage + ":" + tag
	if err := engine(ctx, "GET", "/images/"+name+"/json", nil, nil); !errors.Is(err, errNotThere) {
		return name, err
	}
	var layer bytes.Buffer
	t := tar.NewWriter(&layer)
	t.WriteHeader(&tar.Header{Name: "transplant", Mode: 0o755, Size: int64(len(self)), Typeflag: tar.TypeReg, Format: tar.FormatPAX})
	t.Write(self)
	if err := t.Close(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	q, err := http.NewRequestWithContext(ctx, "POST", "http://docker/images/create?fromSrc=-&repo="+standInImage+"&tag="+tag+"&changes="+url.QueryEscape(`ENTRYPOINT ["/transplant", "stand-in"]`), &layer)
	if err != nil {
		return "", err
	}
	r, err := docker.Do(q)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	if said, _ := io.ReadAll(r.Body); r.StatusCode >= 300 || bytes.Contains(said, []byte(`"error"`)) {
		return "", fmt.Errorf("the Docker engine: %s: %s", r.Status, said)
	}
	return name, nil
}

// second finds a container that was made anew in this one's place although it has moved, by docker compose for example.
func (c *container) second(ctx context.Context) (*inspected, error) {
	var all []struct {
		ID     string `json:"Id"`
		Names  []string
		Labels map[string]string
		Mounts []mount
	}
	if err := engine(ctx, "GET", "/containers/json", nil, &all); err != nil {
		return nil, err
	}
	for _, o := range all {
		if c.replacedBy(o.ID, o.Names, o.Labels, o.Mounts) {
			if i, err := inspect(ctx, o.ID); err != nil || i.State.Running {
				return i, err
			}
		}
	}
	return nil, errNotThere
}

// replacedBy knows such a container. The name alone does not make it one: somebody may want to use it for something else.
func (c *container) replacedBy(id string, names []string, labels map[string]string, mounts []mount) bool {
	same := slices.ContainsFunc(mounts, func(m mount) bool { return m.Source != "" && slices.Contains(c.Sources, m.Source) })
	return id != c.ID && (c.Service != "" && service(labels) == c.Service || slices.Contains(names, "/"+c.Name) && same)
}

// whosePlace says for which of all containers that have moved somebody made this one. Two of one stack may have moved.
func (c *container) whosePlace(ctx context.Context, i *inspected) *container {
	in := func(c *container) bool { return c.replacedBy(i.ID, []string{i.Name}, i.Config.Labels, i.Mounts) }
	if in(c) {
		return c
	}
	for _, dir := range Journals() {
		if j, err := readJournal(dir); err == nil && j.Step == "done" && j.Leaving != decided && j.Leaving != gone && in(&j.Container) {
			return &j.Container
		}
	}
	return nil
}

// service is what docker compose knows a container by, if it made it to run that service. docker compose run makes others.
func service(labels map[string]string) string {
	const compose = "com.docker.compose."
	if labels[compose+"service"] == "" || strings.EqualFold(labels[compose+"oneoff"], "true") {
		return ""
	}
	return labels[compose+"project"] + "/" + labels[compose+"service"] + "/" + labels[compose+"container-number"]
}

// keepOut keeps from everybody what may not be heard from Docker any more: the old copy, if somebody let it run again, and another
// container in its place. there says that the original keeps its place in Docker itself.
func (c *container) keepOut(ctx context.Context, say func(string, ...any)) (there bool, err error) {
	i, err := inspect(ctx, c.ID)
	if err != nil && !errors.Is(err, errNotThere) {
		return false, err
	}
	switch {
	case i.State.Running && i.State.Pid != c.PID:
		return false, c.shutOut(ctx, i, "somebody started the old copy in Docker", say)
	case i.State.Running && !i.State.Paused:
		if err := pause(ctx, c.ID); err != nil {
			return false, fmt.Errorf("the old copy runs again in Docker: %w", err)
		}
		say("%s: somebody let the old copy in Docker go on. It is paused again, because %s has moved", c.Name, c.Name)
		fallthrough
	case i.State.Running:
		return true, nil
	}
	if i, err = c.second(ctx); errors.Is(err, errNotThere) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return false, c.shutOut(ctx, i, "somebody made another container in its place, "+strings.TrimPrefix(i.Name, "/"), say)
}

// shutOut is for a container that runs on the files from before the move. Whoever writes to it loses that, so it is off its networks at
// once. Then it is stopped. But docker compose may wait for it before it starts the rest of the stack, so it gets two minutes for that.
func (c *container) shutOut(ctx context.Context, i *inspected, why string, say func(string, ...any)) error {
	var off []error
	for network := range i.NetworkSettings.Networks {
		if err := engine(ctx, "POST", "/networks/"+network+"/disconnect", map[string]any{"Container": i.ID, "Force": true}, nil); err != nil && !errors.Is(err, errNotThere) {
			if now, no := inspect(ctx, i.ID); no == nil && now.on(network).NetworkID != "" || no != nil && !errors.Is(no, errNotThere) {
				off = append(off, err) // or else somebody was quicker
			}
		}
	}
	if len(off) == 0 && len(i.NetworkSettings.Networks) > 0 {
		triedBefore.Delete(c.ID) // its address and its ports are free now
		shutOutAt.Store(c.ID, time.Now())
	}
	// Not since it was started: one that ends without a network, and that Docker starts again each time, would never be stopped.
	last, _ := outSince.Load(i.ID)
	out, _ := last.(seen)
	now := time.Now()
	if now.Sub(out.last) > time.Minute { // it had ended meanwhile, or is new
		out.first = now
	}
	out.last = now
	outSince.Store(i.ID, out)
	if until := out.first.Add(2 * time.Minute); len(off) == 0 && service(i.Config.Labels) != "" && time.Now().Before(until) && Watched() {
		runsUntil.Store(until.Add(10 * time.Second).UnixNano())
		say("%s: %s, with the files from before the move. Nobody reaches that one any more, and it is stopped once docker compose has started the rest", c.Name, why)
		return nil
	}
	if err := engine(ctx, "POST", "/containers/"+i.ID+"/stop?t=2", nil, nil); err != nil {
		return errors.Join(fmt.Errorf("%s, and it runs on: %w", why, err), errors.Join(off...))
	}
	outSince.Delete(i.ID)
	say("%s: %s, with the files from before the move. That one is stopped, because %s has moved", c.Name, why, c.Name)
	return nil
}

// guardPlace lets a stand-in take the original's place in Docker. That takes others off the network for a moment, so if it fails it is
// tried again soon, because somebody may only have been quicker, and then less and less often. If there is no network, it takes nobody off.
func (c *container) guardPlace(ctx context.Context, say func(string, ...any)) error {
	last, _ := triedBefore.Load(c.ID)
	before, _ := last.(attempt)
	if time.Now().Before(before.again) {
		return nil
	}
	placing.Lock()
	defer placing.Unlock()
	err := c.standIn(ctx, say)
	if err == nil || errors.Is(err, errNotThere) {
		triedBefore.Delete(c.ID)
		return err
	}
	wait := min(max(4*before.wait, 4*time.Second), 5*time.Minute)
	triedBefore.Store(c.ID, attempt{time.Now().Add(wait), wait})
	return err
}

type seen struct{ first, last time.Time }

type attempt struct {
	again time.Time
	wait  time.Duration
}

var (
	triedBefore sync.Map     // by container, the last attempt, if it failed
	shutOutAt   sync.Map     // by container, when another one was last found in its place
	outSince    sync.Map     // by the ID of such another one, when it was found first and last
	runsUntil   atomic.Int64 // when the last of those is to be stopped, so somebody has to be there then
	placing     sync.Mutex   // on Docker's own bridge two stand-ins at once would take each other's address
)
