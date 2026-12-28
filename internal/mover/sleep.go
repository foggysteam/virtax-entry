package mover

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"time"

	"transplant/internal/tcp"
	"transplant/internal/wire"
)

// A container that has nothing to do can sleep: its machine is put away on the disk of virtax, and uses no memory and no
// processor. Its clients do not notice, because this host is still in between. It keeps what arrives, and answers for the
// container when somebody only asks if it is still there, as Docker's proxy does every 15 seconds. With the first packet that
// says anything more, the machine wakes up, and gets it.
type asleep struct {
	Since       time.Time
	Connections []tcp.Connection // how far they had come when it fell asleep
}

func connections(n int) string {
	if n == 1 {
		return "1 connection"
	}
	return fmt.Sprintf("%d connections", n)
}

var (
	errBusy   = errors.New("somebody waits for an answer from it")
	errUnsaid = errors.New("what it said last has not arrived everywhere")
	errDirect = errors.New("somebody is connected straight to its machine, and could not wake it")
)

// fallAsleep puts the container's machine to sleep. If it turns out that somebody waits for an answer, it does not, unless it
// must. Even then the program gets some seconds to give that answer: most take a moment only, and whoever waits for it would
// not ask again. The gate may also have closed on an answer that was on its way. A machine that sleeps cannot send it again,
// so then the gate opens for a moment, and it is tried again.
func (j *journal) fallAsleep(ctx context.Context, must bool) error {
	alone, err := j.room(ctx, 5*time.Second)
	if err != nil {
		return err
	}
	defer alone.Close()
	for try := 1; ; try++ {
		err := j.fallAsleepNow(ctx, must && try == 10)
		if again := errors.Is(err, errUnsaid) || must && (errors.Is(err, errBusy) || errors.Is(err, errDirect)); !again || try == 10 {
			return err
		}
		time.Sleep(300 * time.Millisecond) // TCP sends it again after a fifth of a second
	}
}

func (j *journal) fallAsleepNow(ctx context.Context, whatever bool) error {
	c := &j.Container
	die("hush", "before")
	if err := c.hush(ctx); err != nil {
		return errors.Join(err, c.speakAgain(ctx))
	}
	var all []tcp.Connection
	err := j.Machine.client().Call(ctx, "connections", struct{}{}, &all)
	if n := count(all, func(c tcp.Connection) bool { return c.Unsaid > 0 }); err == nil && n > 0 && !whatever {
		err = fmt.Errorf("%w: on %d of its %d connections", errUnsaid, n, len(all))
	}
	if n := count(all, func(c tcp.Connection) bool { return c.Asked }); err == nil && n > 0 && !whatever {
		err = fmt.Errorf("%w: on %d of its %d connections the client spoke last", errBusy, n, len(all))
	}
	var now wire.Clients
	if err == nil && !whatever {
		if err = j.Machine.client().Call(ctx, "clients", struct{}{}, &now); err == nil && now.New > 0 {
			err = fmt.Errorf("%w: %s", errDirect, connections(now.New))
		}
	}
	if err == nil {
		j.Asleep = &asleep{Since: time.Now(), Connections: all}
		err = j.write()
	}
	die("hush", "after")
	if err == nil {
		// Whoever wants something from it waits meanwhile. If virtax cannot do it soon, it stays awake.
		limited, cancel := context.WithTimeoutCause(ctx, time.Minute, errors.New("virtax did not put it away within a minute"))
		if err = vx(limited, nil, "machine", "hibernate", j.Machine.ID, "--wait"); err != nil && limited.Err() != nil {
			err = context.Cause(limited)
		}
		cancel()
	}
	die("hibernate", "after")
	if err != nil {
		return errors.Join(err, j.wake(context.WithoutCancel(ctx)))
	}
	return nil
}

func count(all []tcp.Connection, is func(tcp.Connection) bool) (n int) {
	for _, c := range all {
		if is(c) {
			n++
		}
	}
	return n
}

// wake makes the container go on, wherever it was on its way to sleep or back. It may be repeated.
func (j *journal) wake(ctx context.Context) error {
	if err := awake(ctx, j.Machine.ID, time.Minute); err != nil { // the watcher tries again
		return err
	}
	die("wake", "after")
	if err := j.Container.speakAgain(ctx); err != nil {
		return err
	}
	die("speak", "after")
	j.Asleep = nil
	j.Container.Unsure = true // it did not hear who came meanwhile
	return j.write()
}

// awake wakes a machine that sleeps, or is about to. virtax refuses that while the machine is on its way: to sleep, or awake
// because somebody asked before, and was killed. Then this waits until it has arrived.
func awake(ctx context.Context, id string, long time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, long)
	defer cancel()
	for {
		var now struct{ Phase, Wanted string }
		if err := vx(ctx, &now, "machine", "get", id); err != nil {
			return err
		}
		if now.Phase != "hibernated" && now.Wanted != "hibernated" {
			return nil
		}
		err := vx(ctx, nil, "machine", "wake", id, "--wait")
		if exit := (*exec.ExitError)(nil); err == nil || !errors.As(err, &exit) || exit.ExitCode() != cannotNow {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

const cannotNow = 4 // how vx ends if something cannot be done in the state that it is in

// Sleep puts a container that has moved to sleep now, or whenever it has had nothing to do for some time.
func Sleep(ctx context.Context, name string, after time.Duration, must bool, say func(string, ...any)) error {
	j, held, err := find(ctx, name)
	if err != nil {
		return err
	}
	defer held.Close()
	if doors, err := j.Container.doors(ctx); err != nil {
		return err
	} else if len(doors) > 0 {
		return fmt.Errorf("%[1]s has an address of its own, and who comes that way could not wake it. If it is to sleep, take that away first: transplant open %[1]s --close", name)
	}
	if after > 0 {
		j.Rest = after
		say("%s sleeps from now on whenever it has had nothing to do for %s, and wakes up when somebody needs it", name, after)
		return j.write()
	}
	if j.Asleep != nil {
		say("%s sleeps already", name)
		return nil
	}
	began := time.Now()
	if err := j.fallAsleep(ctx, must); errors.Is(err, errBusy) || errors.Is(err, errUnsaid) || errors.Is(err, errDirect) {
		return fmt.Errorf("%s stays awake: %w. To put it to sleep all the same, say --now", name, err)
	} else if err != nil {
		return err
	}
	say("%s sleeps, after %.1f s, with %s open. The first packet that says anything wakes it", name, time.Since(began).Seconds(), connections(len(j.Asleep.Connections)))
	return nil
}

// Wake wakes a container, which then stays awake.
func Wake(ctx context.Context, name string, say func(string, ...any)) error {
	j, held, err := find(ctx, name)
	if err != nil {
		return err
	}
	defer held.Close()
	j.Rest = 0
	if j.Asleep == nil {
		say("%s is awake, and stays so", name)
		return j.write()
	}
	slept, began := time.Since(j.Asleep.Since), time.Now()
	if err := j.wake(ctx); err != nil {
		return err
	}
	say("%s is awake again, after %s of sleep. It took %.0f ms", name, slept.Round(time.Second), ms(time.Since(began)))
	return nil
}

// needed looks at a packet for a container that sleeps. It says no if this host can answer it, or if it says nothing new.
func (s *asleep) needed(packet []byte) (what string, yes bool, answer []tcp.Segment) {
	q, ok := tcp.Parse(packet)
	if !ok {
		return "a packet that is not TCP", true, nil
	}
	i := slices.IndexFunc(s.Connections, func(c tcp.Connection) bool { return c.Here == q.To && c.There == q.From })
	if i < 0 {
		return fmt.Sprintf("a new connection from %s", q.From), true, nil
	}
	c := s.Connections[i]
	if c.Says(q) {
		return fmt.Sprintf("%s, which has been connected all the time", q.From), true, nil
	}
	if a, ok := c.Answer(q); ok {
		answer = append(answer, a)
	}
	return "", false, answer
}

// restless keeps in mind since when a container has had nothing to do.
type restless struct {
	since time.Time
	last  wire.Idle
	at    time.Time
}

// rested says whether it has had nothing to do for so long: nothing was said on any connection, none was opened, nobody
// waits for an answer or is connected straight to the machine, and it used no more than a twentieth of a processor.
func (r *restless) rested(now wire.Idle, at time.Time, long time.Duration) bool {
	if r.at.IsZero() || now.Events != r.last.Events || now.Asked > 0 || now.Direct > 0 || now.CPU-r.last.CPU > at.Sub(r.at)/20 {
		r.since = at
	}
	if quiet := at.Add(-now.Quiet); now.Quiet < long && quiet.After(r.since) {
		r.since = quiet
	}
	r.last, r.at = now, at
	return at.Sub(r.since) >= long
}
