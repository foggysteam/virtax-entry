package mover

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"transplant/internal/tcp"
	"transplant/internal/wire"
)

// After a move this host still leads its clients to the container, because an open connection cannot be told to go elsewhere.
// Nothing else needs it. So the container can get an address of its own beside the old one, clients change over whenever it
// suits them, and once nobody comes this way any more, the container leaves this host for good.

// opened is the label of the public ports that lead straight to the container. Unlike the ports that the move itself needs,
// they outlive what this host keeps.
func (c *container) opened() string { return "transplant-open=" + c.short() }

const leadsTo = "transplant-port" // the label that says to which port of the container one leads

// doors are the container's own addresses, by its ports.
func (c *container) doors(ctx context.Context) (map[int]thing, error) {
	all, err := list(ctx, "port", c.opened())
	found := map[int]thing{}
	for _, p := range all {
		if n, err := strconv.Atoi(p.Labels[leadsTo]); err == nil {
			found[n] = p
		}
	}
	return found, err
}

func (t thing) at() string { return net.JoinHostPort(t.Address, strconv.Itoa(t.Port)) }

func addressesOf(doors map[int]thing) map[string]string {
	all := map[string]string{}
	for port, p := range doors {
		all[strconv.Itoa(port)] = p.at()
	}
	return all
}

type Opening struct {
	Ports []int    // of the container. Default: those that it publishes
	From  []string // who may come. Nothing: everybody
	Port  int      // which number it gets outside
	Range string
}

// Open gives a container that has moved an address of its own in virtax. What this host does for it goes on as before.
func Open(ctx context.Context, name string, o Opening, say func(string, ...any)) (at map[string]string, err error) {
	j, held, err := find(ctx, name)
	if err != nil {
		return nil, err
	}
	defer held.Close()
	c, x := &j.Container, &j.Machine
	ports := o.Ports
	if len(ports) == 0 {
		ports = c.Ports
	}
	switch {
	case len(ports) == 0:
		return nil, fmt.Errorf("%s publishes no port. Say which one: transplant open %s 5432 --from ADDRESS", name, name)
	case o.Port > 0 && len(ports) > 1:
		return nil, fmt.Errorf("%s has %d ports, and --port is for one", name, len(ports))
	}
	if j.Asleep != nil || j.Rest > 0 {
		if j.Asleep != nil {
			if err := j.wake(ctx); err != nil {
				return nil, err
			}
		}
		j.Rest = 0
		if err := j.write(); err != nil {
			return nil, err
		}
		say("%s stays awake from now on, because who comes straight to the machine could not wake it", name)
	}
	if err := x.client().Call(ctx, "open", ports, nil); err != nil {
		return nil, err
	}
	defer func() { // what got no address after all is not to answer in virtax's network either
		if err != nil {
			if doors, no := c.doors(context.WithoutCancel(ctx)); no == nil {
				x.client().Call(context.WithoutCancel(ctx), "close", slices.DeleteFunc(slices.Clone(ports), func(p int) bool { return doors[p].ID != "" }), nil)
			}
		}
	}()
	if o.Range == "" {
		o.Range = x.Range
	}
	if o.Range == "" {
		all, err := ranges(ctx)
		if err != nil {
			return nil, err
		}
		if len(all) == 0 {
			return nil, fmt.Errorf("virtax has no range of public ports (vx range list). Within its network %s answers at %s", name, x.Address)
		}
		o.Range = all[0].Name
	}
	var from []string
	for _, f := range o.From {
		from = append(from, "--from", f)
	}
	doors, err := c.doors(ctx)
	if err != nil {
		return nil, err
	}
	for _, port := range ports {
		p, there := doors[port]
		if there && o.Port > 0 && p.Port != o.Port {
			return nil, fmt.Errorf("port %d of %s is open at %s already. To change that, first: transplant open %s --close", port, name, p.at(), name)
		}
		if there {
			err = vx(ctx, nil, append([]string{"port", "allow", p.ID}, from...)...)
		} else {
			args := append([]string{"port", "allocate", o.Range, "tcp", "--name", c.Name, "--label", of(c.ID), "--label", c.opened(),
				"--label", fmt.Sprintf("%s=%d", leadsTo, port), "--to", fmt.Sprintf("%s:eth0:%d", x.ID, port)}, from...)
			if o.Port > 0 {
				args = append(args, "--port", strconv.Itoa(o.Port))
			}
			err = vx(ctx, &p, args...)
		}
		if err != nil {
			return addressesOf(doors), err
		}
		doors[port] = p
		say("port %d of %s: %s, for %s", port, name, p.at(), whom(o.From))
		if x.near() {
			say("and from this host, which has that address itself, and from the containers on it: %s:%d", x.Address, port)
		}
	}
	return addressesOf(doors), nil
}

func whom(from []string) string {
	if len(from) == 0 {
		return "everybody"
	}
	return strings.Join(from, ", ")
}

// Shut takes the container's own addresses away again, or those of some ports. Who came straight there loses the connection.
func Shut(ctx context.Context, name string, ports []int, say func(string, ...any)) error {
	j, held, err := find(ctx, name)
	if err != nil {
		return err
	}
	defer held.Close()
	doors, err := j.Container.doors(ctx)
	if err != nil {
		return err
	}
	if len(ports) == 0 {
		ports = slices.Sorted(maps.Keys(doors))
	}
	if len(ports) > 0 && j.Asleep == nil {
		if err := j.Machine.client().Call(ctx, "close", ports, nil); err != nil { // as long as they can be told
			return err
		}
	}
	var none []error
	for _, port := range ports {
		if doors[port].ID == "" { // the machine was told all the same: an open that was cut off may have left it answering in virtax's network
			none = append(none, fmt.Errorf("port %d of %s has no address of its own", port, name))
			continue
		}
		if err := vx(ctx, nil, "port", "release", doors[port].ID); err != nil {
			return err
		}
		say("port %d of %s is not at %s any more", port, name, doors[port].at())
		delete(doors, port)
	}
	if len(doors) == 0 {
		say("%s has no address of its own. Its clients reach it by way of this host", name)
	}
	return errors.Join(none...)
}

// leaving says how far a container has come that is about to leave this host.
type leaving string

const (
	looking leaving = "looking" // the gate is closed, to see whether anybody still comes this way. It may still stay
	decided leaving = "decided" // the machine may have been told. There is no way but on
	gone    leaving = "gone"    // the machine has confirmed it, and what is left to do is here
)

// unreached names the published ports that have no address of their own, and what to do about each.
func (c *container) unreached(doors map[int]thing) error {
	if len(doors) == 0 {
		return fmt.Errorf("nobody outside virtax could reach %[1]s then, because it has no address of its own yet. First: transplant open %[1]s --from ADDRESS", c.Name)
	}
	for _, port := range slices.Sorted(maps.Keys(c.Opened)) {
		if n := tcpPort(port); n == 0 {
			return fmt.Errorf("nobody could reach port %s of %s then, because an address of its own is for TCP only", port, c.Name)
		} else if doors[n].ID == "" {
			return fmt.Errorf("nobody outside virtax could reach port %[2]d of %[1]s then, because that has no address of its own yet. First: transplant open %[1]s %[2]d --from ADDRESS", c.Name, n)
		}
	}
	return nil
}

// Leave ends all that a container which has moved still needs this host for. It goes on in its machine, with its memory and
// with whoever came straight there. Whoever still comes this way loses the connection, so somebody has to be sure of that,
// or nobody may have come for some time.
func Leave(ctx context.Context, name string, sure bool, quietFor time.Duration, say func(string, ...any)) error {
	j, held, err := find(ctx, name)
	if err != nil {
		return err
	}
	defer held.Close()
	c := &j.Container
	doors, err := c.doors(ctx)
	if err != nil {
		return err
	}
	if err := c.unreached(doors); err != nil && !sure {
		return fmt.Errorf("%w. If it is right as it is: transplant leave %s --yes", err, name)
	}
	if j.Asleep != nil {
		if err := j.wake(ctx); err != nil {
			return err
		}
	}
	if err := j.letIn(ctx); err != nil { // if it is still shut after a way back that was given up
		return err
	}
	if len(doors) > 0 { // that they answer cannot be put right any more afterwards
		if err := j.Machine.client().Call(ctx, "open", slices.Sorted(maps.Keys(doors)), nil); err != nil {
			return err
		}
	}
	if err := j.nobodyComes(ctx, sure, quietFor); err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx) // from here on it has to end one way or the other
	j.Leaving, j.Rest = looking, 0
	if err := j.write(); err != nil {
		return err
	}
	die("leave", "before")
	if err := c.hush(ctx); err != nil && !c.noWay(ctx) {
		return errors.Join(err, j.stay(ctx))
	}
	// Once more, now that nobody can come any more. Whoever is still there gets to know that it is over.
	err = j.nobodyComes(ctx, sure, quietFor)
	if err == nil && !sure && c.waitedFor(ctx) {
		err = fmt.Errorf("somebody came to %s by way of this host just now", name)
	}
	if err != nil {
		return errors.Join(err, j.stay(ctx))
	}
	if sure {
		if err := j.Machine.client().Call(ctx, "connections", struct{}{}, &j.Ended); err != nil {
			return errors.Join(err, j.stay(ctx))
		}
	}
	die("leave", "after")
	j.Leaving = decided
	if err := j.write(); err != nil {
		return err // nobody can say what the disk has now, and transplant recover goes by that
	}
	die("decided", "after")
	if err := j.goOnLeaving(ctx, say); err != nil {
		return fmt.Errorf("%s is on its way: %w. Run: transplant recover", name, err)
	}
	return nil
}

// nobodyComes makes sure that nobody needs the container's way through this host, now or for some time already, and that it
// needs nobody there itself. Or else somebody has to be sure.
func (j *journal) nobodyComes(ctx context.Context, sure bool, quietFor time.Duration) error {
	c := &j.Container
	var now wire.Clients
	if err := j.Machine.client().Call(ctx, "clients", struct{}{}, &now); err != nil || sure {
		return err
	}
	var all []string
	if len(now.Old) > 0 {
		for ip, n := range now.Old {
			all = append(all, fmt.Sprintf("%d with %s", n, c.who(ip)))
		}
		slices.Sort(all)
		return fmt.Errorf("%[1]s still has connections by way of this host: %[2]s. They would end. Let those change over first, or say: transplant leave %[1]s --yes", c.Name, strings.Join(all, ", "))
	}
	for _, set := range []string{"came", "called"} {
		lately, err := c.lately(ctx, set, quietFor)
		if err != nil {
			return err
		}
		const since = "0.0.0.0"
		known, short := lately[since]
		delete(lately, since)
		for ip, ago := range lately {
			all = append(all, fmt.Sprintf("%s %s ago", c.who(ip), ago))
		}
		slices.Sort(all)
		most := all[:min(len(all), 5)]
		if more := len(all) - len(most); more > 0 {
			most = append(slices.Clone(most), fmt.Sprintf("and %d more", more))
		}
		how := fmt.Sprintf("It leaves once that is %[2]s ago. To wait less long, say --quiet-for, or if they do not matter: transplant leave %[1]s --yes", c.Name, quietFor)
		switch {
		case len(all) > 0 && set == "came":
			return fmt.Errorf("nobody is connected to %s by way of this host now, but some came lately: %s. %s", c.Name, strings.Join(most, ", "), how)
		case len(all) > 0:
			return fmt.Errorf("%s itself needs others on its networks here, which it could not reach any more: %s. %s", c.Name, strings.Join(most, ", "), how)
		case short:
			return fmt.Errorf("nobody has come to %[1]s by way of this host, but it has only been looking for %[2]s. It leaves after %[3]s. To wait less long, say --quiet-for, or if you are sure: transplant leave %[1]s --yes", c.Name, known, quietFor)
		}
	}
	return nil
}

// who names somebody by the name in Docker, if there is one.
func (c *container) who(ip string) string {
	name := ip
	for called, at := range c.Names {
		if slices.Contains(at, ip) && (name == ip || len(called) > len(name)) { // the longest says most
			name = called
		}
	}
	if slices.ContainsFunc(c.Links, func(l link) bool { return l.Gateway == ip }) {
		name = "this host"
	}
	if name != ip {
		name += " (" + ip + ")"
	}
	return name
}

// goOnLeaving does what is left to do once it was decided. It may be repeated.
func (j *journal) goOnLeaving(ctx context.Context, say func(string, ...any)) error {
	for end := time.Now().Add(15 * time.Second); j.Leaving == decided; time.Sleep(200 * time.Millisecond) {
		if err := j.Machine.client().Call(ctx, "leave", struct{}{}, nil); err == nil {
			j.Leaving = gone
			if err := j.write(); err != nil {
				return err
			}
		} else if time.Now().After(end) {
			return err
		}
	}
	die("gone", "after")
	var ends []tcp.Segment
	for _, c := range j.Ended {
		ends = append(ends, c.Resets()...)
	}
	if err := tcp.Send(ends...); err != nil {
		say("the clients of %s were not told that it is over, and find out by themselves: %v", connections(len(j.Ended)), err)
	}
	doors, _ := j.Container.doors(ctx)
	points, _ := pointsOf(ctx, j.Container.ID)
	if err := j.letGo(ctx); err != nil {
		return err
	}
	var at []string
	for port, address := range addressesOf(doors) {
		at = append(at, fmt.Sprintf("port %s is at %s", port, address))
	}
	slices.Sort(at)
	c, x := &j.Container, &j.Machine
	say("%s has left this host, which keeps nothing for it any more. It goes on in machine %s (%s): %s", c.Name, x.Name, x.ID, strings.Join(append(at, "within virtax's network it is at "+x.Address), ", "))
	if x.near() {
		say("this host is a virtax worker itself, and the machine may run on it. Before you switch it off: vx node drain")
	}
	if len(points) > 0 {
		say("its points are virtax's now: vx point list --label %s", of(c.ID))
	}
	if c.Service != "" {
		say("take it out of its compose file: the next docker compose up would make a new one, with the files from before the move")
	}
	return nil
}
