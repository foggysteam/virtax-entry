package mover

import (
	"context"
	"errors"
	"fmt"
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

var errBusy = errors.New("somebody waits for an answer from it")

// fallAsleep puts the container's machine to sleep. If it turns out that somebody waits for an answer, it does not, unless it must.
func (j *journal) fallAsleep(ctx context.Context, must bool) error {
	c := &j.Container
	die("hush", "before")
	if err := c.hush(ctx); err != nil {
		return errors.Join(err, c.speakAgain(ctx))
	}
	var all []tcp.Connection
	err := j.Machine.client().Call(ctx, "connections", struct{}{}, &all)
	if err == nil && !must {
		if n := len(slices.DeleteFunc(slices.Clone(all), func(c tcp.Connection) bool { return !c.Asked })); n > 0 {
			err = fmt.Errorf("%w: on %d of its %d connections the client spoke last", errBusy, n, len(all))
		}
	}
	if err == nil {
		j.Asleep = &asleep{Since: time.Now(), Connections: all}
		err = j.write()
	}
	die("hush", "after")
	if err == nil {
		err = vx(ctx, nil, "machine", "hibernate", j.Machine.ID, "--wait")
	}
	die("hibernate", "after")
	if err != nil {
		return errors.Join(err, j.wake(context.WithoutCancel(ctx)))
	}
	return nil
}

// wake makes the container go on, wherever it was on its way to sleep or back. It may be repeated.
func (j *journal) wake(ctx context.Context) error {
	var now struct{ Phase, Wanted string }
	if err := vx(ctx, &now, "machine", "get", j.Machine.ID); err != nil {
		return err
	}
	if now.Phase == "hibernated" || now.Wanted == "hibernated" {
		if err := vx(ctx, nil, "machine", "wake", j.Machine.ID, "--wait"); err != nil {
			return err
		}
	}
	die("wake", "after")
	if err := j.Container.speakAgain(ctx); err != nil {
		return err
	}
	die("speak", "after")
	j.Asleep = nil
	return j.write()
}

// Sleep puts a container that has moved to sleep now, or whenever it has had nothing to do for some time.
func Sleep(ctx context.Context, name string, after time.Duration, must bool, say func(string, ...any)) error {
	j, held, err := find(ctx, name)
	if err != nil {
		return err
	}
	defer held.Close()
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
	if err := j.fallAsleep(ctx, must); errors.Is(err, errBusy) {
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
// waits for an answer, and it used no more than a twentieth of a processor.
func (r *restless) rested(now wire.Idle, at time.Time, long time.Duration) bool {
	if r.at.IsZero() || now.Events != r.last.Events || now.Asked > 0 || now.CPU-r.last.CPU > at.Sub(r.at)/20 {
		r.since = at
	}
	if quiet := at.Add(-now.Quiet); now.Quiet < long && quiet.After(r.since) {
		r.since = quiet
	}
	r.last, r.at = now, at
	return at.Sub(r.since) >= long
}
