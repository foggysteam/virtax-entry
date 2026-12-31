package mover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/ckpt"
	"transplant/internal/mirror"
	"transplant/internal/run"
	"transplant/internal/wire"
)

type Options struct {
	Container  string
	Machine    string // the new machine's name
	Network    string // the virtax network it joins
	Range      string // of public ports, for a host that is no virtax worker. Empty: the first
	As         string // this host's address as virtax sees it, if not its own
	CPUs       int
	Memory     int64 // bytes, 0: by what the container uses
	CRIU       string
	HeldAtMost time.Duration
	CopyShared bool // take along files that another running container uses too
	OtherCPU   bool // move even if the machine's processor can do less than this one
	NoPrecopy  bool
	FullSpeed  bool // copy files as fast as they go, however slow the container's disk gets
	Rehearse   bool
	Fork       bool // the original goes on here, and the copy by itself there
	NoInternet bool // for that copy
	Say        func(format string, args ...any)
}

// Result is what a move measured.
type Result struct {
	Container  string  `json:"container"`
	Machine    string  `json:"machine"`
	Address    string  `json:"address"`
	Kernel     string  `json:"kernel"`
	Rehearsal  bool    `json:"rehearsal,omitempty"`
	Fork       *Fork   `json:"fork,omitempty"`
	HeldMS     float64 `json:"held_ms"` // from the pause to the gate open and the queues let go
	Processes  int     `json:"processes"`
	Rounds     []Round `json:"rounds"`
	FilesBytes []int64 `json:"files_bytes"` // each pass, the last one while the container stood still
	FilesRead  []int64 `json:"files_read"`  // the same, to find out what has changed
	FilesWhole int64   `json:"-"`
	Steps      []Step  `json:"steps"`
	Retries    int     `json:"retries,omitempty"`
	// What the step "copy" was made of. The files go beside the memory, and the small images after it.
	Copy struct {
		FilesMS  int64 `json:"files_ms"`
		MemoryMS int64 `json:"memory_ms"`
		ImagesMS int64 `json:"images_ms"`
	} `json:"copy"`
	// What the step "restore" waited for. The disk is waited for after the processes, and the journal beside both.
	Restore struct {
		FitMS       int64 `json:"fit_ms"`
		ProcessesMS int64 `json:"processes_ms"`
		DiskMS      int64 `json:"disk_ms"`
		JournalMS   int64 `json:"journal_ms"`
	} `json:"restore"`

	container *container
	by        machine
}

type Round struct {
	Pages    uint64  `json:"pages"`
	FrozenMS float64 `json:"frozen_ms"`
}

type Step struct {
	Name string  `json:"name"`
	MS   float64 `json:"ms"`
}

type move struct {
	Options
	c      *container
	j      *journal
	agent  wire.Client
	files  *mirror.Sender
	disk   *mirror.Disk
	mapped map[mirror.Inode]bool
	still  bool      // the container stands still, or soon will
	held   time.Time // since when it does
	r      Result
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// step runs one named part of a move. TRANSPLANT_DIE=name:before or name:after kills this process there, as a power cut
// would: nothing is cleaned up. The failure tests go through every one of them.
func (m *move) step(name string, do func() error) error {
	m.j.Step = name
	die(name, "before")
	began := time.Now()
	err := do()
	if err == nil {
		err = fails(name)
	}
	took := time.Since(began)
	m.r.Steps = append(m.r.Steps, Step{name, ms(took)})
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	die(name, "after")
	return nil
}

func die(name, when string) {
	if os.Getenv("TRANSPLANT_HALT") == name+":"+when {
		unix.Kill(os.Getpid(), unix.SIGSTOP) // a test does something now, and lets it go on
		time.Sleep(50 * time.Millisecond)    // it may be another thread that gets the signal, and this one would go on for a moment
	}
	if os.Getenv("TRANSPLANT_DIE") == name+":"+when {
		unix.Kill(os.Getpid(), unix.SIGKILL)
		select {}
	}
}

// fails is for tests too: something goes wrong in the mover. Whoever cleans up after it is not told so.
func fails(what string) error {
	if os.Getenv("TRANSPLANT_WORKER") != "" && slices.Contains(strings.Split(os.Getenv("TRANSPLANT_FAIL"), ","), what) {
		return errors.New("a test wants this to fail")
	}
	return nil
}

// Move moves a container. Unless it returns that the move went through, the original runs on as if nothing had happened.
func Move(ctx context.Context, o Options) (*Result, error) {
	c, err := examine(ctx, o.Container, o.CopyShared)
	if err != nil {
		return nil, err
	}
	if !o.Fork {
		if err := c.lends(ctx); err != nil {
			return nil, err
		}
	}
	held, err := claim(c.dir(), 0)
	if err != nil {
		return nil, err
	}
	defer held.Close()
	if _, err := readJournal(c.dir()); err == nil {
		return nil, fmt.Errorf("an earlier move of %s did not end. Run: transplant recover", c.Name)
	}
	if err := c.addressIsFree(ctx); err != nil {
		return nil, errors.Join(err, c.remove())
	}
	trees, err := c.open()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("%s: %w", c.Name, err), c.remove())
	}
	m := &move{Options: o, c: c, files: mirror.NewSender(trees...), mapped: map[mirror.Inode]bool{}}
	m.j = &journal{Container: *c, Boot: bootID(), Mover: os.Getpid(), Since: Started(os.Getpid())}
	if err := m.j.write(); err != nil { // before there is anything that somebody would have to clean up
		return nil, errors.Join(err, c.remove())
	}
	m.files.Doubt = os.Getenv("TRANSPLANT_DOUBT") == "yes" // for the tests: the last pass trusts nothing that saves it from reading a file
	if os.Getenv("TRANSPLANT_FOLLOW") == "no" {            // to measure what it is good for
	} else if seen, err := mirror.Follow(c.table()); err == nil {
		m.files.Seen = seen
	}
	m.r = Result{Container: c.Name, Rehearsal: o.Rehearse, container: c}
	if !Watched() {
		o.Say("nobody looks after moves here. If this server loses its power while %s stands still, it takes a transplant recover to start it again. With transplant watch --install that happens by itself", c.Name)
	}
	if err = os.RemoveAll(c.scratch()); err == nil {
		err = m.run(ctx)
	}
	// Nothing has to be heard from the kernel any more. What follows can take a while, and if this program is killed in it, nobody may
	// find anything that is left to clean up.
	if m.files.Seen != nil {
		m.files.Seen.Close()
	}
	if m.disk != nil {
		m.disk.Close()
	}
	if err == nil && !o.Rehearse && !o.Fork {
		return &m.r, nil
	}
	x := m.j.Machine
	if err == nil && o.Fork {
		m.j.Machine = machine{} // it is no part any more of what has to be undone here
	}
	// The gate, and not the error, says which way to go.
	who, herr := c.holds(context.WithoutCancel(ctx))
	if herr != nil {
		return nil, errors.Join(err, herr)
	}
	if who == moved && errors.Is(err, errNeverSpoke) {
		if herr := c.takeBack(context.WithoutCancel(ctx), false); herr != nil {
			return nil, errors.Join(err, herr)
		}
		who = nobody
	}
	if who == moved {
		return &m.r, fmt.Errorf("the container has moved, but: %w. Run: transplant recover", err)
	}
	back := time.Now()
	if err == nil && o.Fork { // from here on no journal knows of it, until it is complete
		if err = errors.Join(making(x.label()), making("transplant-fork="+x.Mark)); err != nil {
			err = errors.Join(err, abandon(ctx, x.label()))
		}
	}
	if uerr := m.j.undo(context.WithoutCancel(ctx), o.Say); uerr != nil {
		return nil, errors.Join(err, fmt.Errorf("undo: %w. Run: transplant recover", uerr))
	}
	if err == nil && o.Fork {
		m.r.HeldMS = ms(m.j.runs.Sub(m.held))
		m.r.by = x
		if m.r.Fork, err = open(ctx, c, x, &x, x.Mark); err != nil {
			return nil, errors.Join(err, abandon(ctx, x.label()), abandon(ctx, "transplant-fork="+x.Mark))
		}
		// The fork is complete. The ports that were for the move are not its own.
		ports := onlyPorts + x.label()
		if err := making(ports); err != nil {
			return &m.r, err
		}
		made(x.label())
		made("transplant-fork=" + x.Mark)
		if err := remove(ctx, x.label(), "port"); err != nil {
			o.Say("two of virtax's public ports are left over, and transplant recover releases them: %v", err)
		} else {
			made(ports)
		}
		return &m.r, nil
	}
	o.Say("the original runs on, %.0f ms after it was given up", ms(time.Since(back)))
	return &m.r, err
}

func (m *move) run(ctx context.Context) error {
	c, say := m.c, m.Say
	if _, err := m.rings(); err != nil {
		return err
	}
	var host wire.Host
	err := m.step("machine", func() error {
		if err := m.reachMachine(ctx); err != nil {
			return err
		}
		if err := m.agent.Call(ctx, "hello", wire.Hello{Masked: c.Masked, CPU: run.CPU()}, &host); err != nil {
			return err
		}
		if len(host.Lacks) > 0 && !m.OtherCPU {
			return fmt.Errorf("the machine's processor lacks what this one has: %s. Programs find out when they start, and one that uses it would crash there, perhaps much later. If it does not matter, say --other-cpu", strings.Join(host.Lacks, " "))
		}
		if need := c.Memory + c.Memory/16 + 128<<20 + c.Making; host.Memory < need {
			return fmt.Errorf("the container holds %s of memory, and the machine has %s free. It needs %s. Give it more with --memory", size(c.Memory), size(host.Memory), size(need))
		}
		return nil
	})
	if err != nil {
		return err
	}
	m.r.Machine, m.r.Kernel, m.r.Address = m.j.Machine.ID, host.Kernel, m.j.Machine.Address
	way := ""
	if x := m.j.Machine; !x.near() {
		way = fmt.Sprintf(", by way of %s and %s", x.Agent, x.Tunnel)
	}
	say("machine %s at %s%s, kernel %s", m.j.Machine.Name, m.j.Machine.Address, way, host.Kernel)

	err = m.step("prepare", func() error {
		_, port, err := net.SplitHostPort(m.j.Machine.Tunnel)
		if err != nil {
			return err
		}
		p := wire.Prepare{Move: m.j.Machine.Mark, Name: c.Name, Spec: c.Spec, Cgroup: c.Cgroup, Trees: c.Trees, Ports: c.Ports, Private: c.Private, Names: c.Names, Restart: c.Restart.Name, Retries: c.Restart.MaximumRetryCount, StopSignal: c.Stop, OldHost: m.j.Machine.Host, Machine: m.j.Machine.Address}
		p.Tunnel, _ = strconv.Atoi(port)
		for _, l := range c.Links {
			p.Nets = append(p.Nets, l.Net)
		}
		if err := m.agent.Call(ctx, "prepare", p, nil); err != nil {
			return err
		}
		return c.buildGate(ctx, m.j.Machine, string(original))
	})
	if err != nil {
		return err
	}

	ctx, enough := m.watch(ctx)
	defer enough()
	watched := func(ctx context.Context, name string, do func() error) error {
		return m.step(name, func() error {
			err := do()
			if why := context.Cause(ctx); err != nil && why != nil {
				return why // whoever was at work only noticed that it was over
			}
			return err
		})
	}
	// What the restore will need, the machine fetches from its host while files come in.
	warmed := make(chan error, 1)
	go func() {
		if m.NoPrecopy {
			warmed <- nil
			return
		}
		warmed <- m.agent.Call(ctx, "warm", wire.Warm{Bytes: m.needs() + 64<<20, Leave: c.Memory + 128<<20}, nil)
	}()
	if !m.FullSpeed {
		if p := newPace(c.dir()); p != nil {
			defer p.probe.Close()
			m.files.Pace = p.wait
		}
	}
	err = watched(ctx, "files", func() error {
		if err := m.settleFiles(ctx); err != nil {
			return err
		}
		return <-warmed
	})
	if err != nil {
		return err
	}
	say("files: %s while it runs", size(m.r.FilesBytes[0]))
	if m.r.FilesWhole > muchWhole {
		say("  %s of them in large files, which have to be read again while it stands still, because this host cannot tell what is written to them", size(m.r.FilesWhole))
	}

	last := 0
	if !m.NoPrecopy {
		err = watched(ctx, "memory", func() error {
			for before, try := int64(math.MaxInt64), 1; ; try++ {
				if last, err = m.sendMemory(ctx, last); err != nil {
					return err
				}
				if err := m.sendFiles(ctx); err != nil {
					return err
				}
				// A database that writes its memory to its disk just now makes that a long pass, and a long pass leaves much of
				// both for the pause. Then all of it once more, and the rounds need some of the memory that was fetched.
				if !m.filesWorthMore(before) || try == mostTries {
					return nil
				}
				before = m.lastFiles()
				if err := m.settleFiles(ctx); err != nil {
					return err
				}
				if err := m.agent.Call(ctx, "spend", wire.Warm{Bytes: c.Memory/8 + 256<<20}, nil); err != nil {
					return err
				}
			}
		})
		if err != nil {
			return err
		}
	}
	m.files.Pace = nil // what is left is little, and soon the container stands still for it
	if err = watched(ctx, "sync", func() error {
		if err := m.agent.Call(ctx, "sync", struct{}{}, nil); err != nil {
			return err
		}
		flush(10 * time.Second)
		// From here on it is unwanted that Docker starts the original again by itself, for example with this host.
		if !c.OneTime {
			if err := setRestart(ctx, c.ID, restartPolicy{Name: "no"}); err != nil {
				return err
			}
		}
		if n := len(m.r.Rounds); n > 0 { // the last copy will be about as large as the one before, and needs room too
			return m.agent.Call(ctx, "spend", wire.Warm{Bytes: int64(m.r.Rounds[n-1].Pages)*page*5/4 + 16<<20}, nil)
		}
		return nil
	}); err != nil {
		return err
	}

	enough() // from here on there is a limit to all of it
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	limited, cancel := context.WithTimeoutCause(ctx, m.HeldAtMost, fmt.Errorf("it stood still for %s, the most that was allowed", m.HeldAtMost))
	defer cancel()
	limited, over := m.j.Machine.whileUp(limited)
	defer over()
	m.agent.Reach = 0
	if err = watched(limited, "hold", func() error { return c.holdNew(limited) }); err != nil {
		return err
	}
	m.still = true
	began := time.Now()
	for try := 1; ; try++ {
		if err = watched(limited, "pause", func() error { began, err = m.pause(limited); return err }); err == nil {
			break
		}
		// A health check was at work, or the program was slow to accept a connection. Let it finish.
		wait := 700 * time.Millisecond
		if errors.Is(err, errUnaccepted) {
			wait = 50 * time.Millisecond
		} else if !errors.Is(err, errStrangers) {
			return err
		}
		if try == 5 {
			return err
		}
		m.r.Retries++
		if err := unpause(limited, c.ID); err != nil {
			return err
		}
		time.Sleep(wait)
	}
	m.held = began
	// The gate closes after the container has stopped, not before. What it had already written still gets out and is
	// acknowledged. Lost here, it would be sent again only a full second after the restore: a restored connection does not
	// know yet how fast the other side answers.
	if err = watched(limited, "close", func() error { return c.closeGate(limited) }); err != nil {
		return err
	}
	if err = watched(limited, "copy", func() error { return m.copyLast(limited, last) }); err != nil {
		return err
	}
	var back wire.Restored
	err = watched(limited, "restore", func() error {
		// If this host restarts in the middle of the commit, the original is gone and the copy is all there is. The disk has
		// to say so before, and can be told now: until the commit, the gate or the machine still says that it has not moved.
		written, began := make(chan error, 1), time.Now()
		next := *m.j
		next.Step = "commit"
		m.j.ahead = !m.Rehearse && !m.Fork
		go func() {
			if m.Rehearse || m.Fork { // nothing is committed
				written <- nil
				return
			}
			err := next.write()
			m.r.Restore.JournalMS = time.Since(began).Milliseconds()
			written <- err
		}()
		waiting, err := c.waiting()
		if err != nil {
			say("  whether a client waits for an answer is not known: %v", err)
		}
		unread, err := c.unread() // as late as possible: answers to what the program asked still come in
		if err != nil {
			say("  what its UDP sockets have not read is lost: %v", err)
		}
		return errors.Join(m.agent.Call(limited, "restore", wire.Restore{Round: last, Stdio: c.Stdio, Unread: unread, Waiting: waiting, Making: c.Making}, &back), <-written)
	})
	if err != nil {
		return err
	}
	m.r.Processes = back.Processes
	m.r.Restore.FitMS, m.r.Restore.ProcessesMS, m.r.Restore.DiskMS = back.FitMS, back.RestoreMS, back.DiskMS
	for _, change := range back.Changed {
		say("  %s", change)
	}
	if limited.Err() != nil {
		return context.Cause(limited)
	}
	m.r.HeldMS = ms(time.Since(began))
	if m.Rehearse {
		say("rehearsal: the copy runs in the machine with %s, after %.0f ms. Now it is given up", processes(back.Processes), m.r.HeldMS)
		return nil
	}
	if m.Fork {
		err := m.agent.Call(limited, "fork", wire.Which{Move: m.j.Machine.Mark}, nil)
		die("fork", "after")
		return err
	}

	// Nothing may interrupt what follows, not even the user.
	ctx = context.WithoutCancel(ctx)
	if err = m.step("commit", func() error { return c.commit(ctx) }); err != nil {
		return err
	}
	if err = m.step("release", func() error { return m.j.forward(ctx) }); err != nil {
		return err
	}
	m.r.HeldMS = ms(time.Since(began))
	c.endOriginal(ctx)
	m.j.Step = "done"
	say("moved: %s, held still for %.0f ms", processes(back.Processes), m.r.HeldMS)
	if c.Service != "" {
		say("docker compose does not know that yet. Before its next down or up, mark %s as moved in the compose file. docs/usage.md shows how", strings.Split(c.Service, "/")[1])
	}
	err = m.j.write()
	die("done", "after")
	return err
}

func pathTo(ctx context.Context, address string) (self, device string, err error) {
	var routes []struct{ Dev, Prefsrc string }
	if err := run.JSON(ctx, &routes, "ip", "-j", "route", "get", address); err != nil {
		return "", "", err
	}
	if len(routes) != 1 {
		return "", "", fmt.Errorf("no route to the machine at %s", address)
	}
	return routes[0].Prefsrc, routes[0].Dev, nil
}

func (m *move) reachMachine(ctx context.Context) error {
	if err := m.makeMachine(ctx); err != nil {
		return err
	}
	m.agent = m.j.Machine.client()
	// The machine runs. Its agent may need a moment more.
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		err := m.agent.Call(ctx, "status", struct{}{}, nil)
		if err != nil && time.Now().After(end) && !m.j.Machine.near() {
			return fmt.Errorf("%w. The port lets in only %s. If virtax sees this host at another address, say which with --as", err, m.j.Machine.Host)
		}
		if err == nil || time.Now().After(end) || ctx.Err() != nil {
			m.agent.Reach = 15 * time.Second // a machine that has much to do may be slow. Nobody waits for it before the pause
			return err
		}
	}
}

func size(bytes int64) string {
	if bytes < 10<<20 {
		return fmt.Sprintf("%.1f MiB", float64(bytes)/(1<<20))
	}
	return fmt.Sprintf("%d MiB", bytes>>20)
}

// watch makes sure, until it is told to stop, that the machine lives, that its disk still does what it is asked, and that virtax's
// storage pool does not fill up. Without room there, virtax lets the writes of all its machines wait without an end, also of those that
// have nothing to do with this move.
func (m *move) watch(ctx context.Context) (watched context.Context, stop func()) {
	watched, dead := context.WithCancelCause(ctx)
	asking, enough := context.WithCancel(watched)
	var all sync.WaitGroup
	all.Go(func() {
		for asking.Err() == nil {
			var now wire.Status
			if err := m.agent.Call(asking, "status", struct{}{}, &now); err != nil && asking.Err() == nil {
				dead(err)
			} else if now.Stuck > time.Minute {
				dead(fmt.Errorf("the machine's disk has not finished anything for %s. Is virtax's storage pool full? vx node list --json shows poolFree", now.Stuck.Round(time.Second)))
			}
			select {
			case <-asking.Done():
			case <-time.After(time.Second):
			}
		}
	})
	all.Go(func() {
		var last left
		for seen := time.Now(); asking.Err() == nil; {
			began := time.Now()
			if now, ok := roomFor(asking, m.j.Machine.ID); ok {
				lost := uint64(0)
				if last.known && last.worker == now.worker { // virtax may not have answered for a while, and then this is more than goes from look to look
					lost = until(last.free-min(now.free, last.free), began.Sub(seen), time.Since(began)+time.Second)
				}
				if err := now.lasts(lost); err != nil && asking.Err() == nil {
					dead(err)
				}
				last, seen = now, began
			}
			select {
			case <-asking.Done():
			case <-time.After(time.Second):
			}
		}
	})
	return watched, func() {
		enough()
		all.Wait()
	}
}

// stream sends a pass of files over a connection of its own and waits until the machine has all of it.
func (m *move) stream(ctx context.Context, what wire.Files, send func(io.Writer) error) error {
	agent := m.agent
	if !m.still {
		agent.Patient = true // while the program runs, a slow disk over there may take its time. See watch
	}
	conn, err := agent.Stream(ctx, "files", what)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	serr := send(conn)
	if err := wire.Answer(conn, nil); err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return errors.Join(serr, err)
	}
	return serr
}

func (m *move) sendFiles(ctx context.Context) error {
	look := func() error {
		now, err := m.c.mapped()
		for file := range now {
			m.mapped[file] = true
		}
		return err
	}
	if err := look(); err != nil {
		return err
	}
	suspect, done, looked := maps.Clone(m.mapped), make(chan struct{}), make(chan error, 1)
	go func() {
		if m.still {
			looked <- nil
			return
		}
		// A write through a mapping can hide only behind an earlier one, to the same page, and only if a file was copied more
		// than a second after that. So such a mapping is there for more than a second, and looking more often finds them all.
		for {
			select {
			case <-time.After(400 * time.Millisecond):
				look()
			case <-done:
				looked <- look()
				return
			}
		}
	}()
	var sent mirror.Sent
	err := m.stream(ctx, wire.Files{}, func(w io.Writer) (err error) {
		m.files.Still = m.still
		sent, err = m.files.Pass(w, suspect)
		return err
	})
	close(done)
	if err = errors.Join(err, <-looked); err != nil {
		return err
	}
	if len(sent.Missed) > 0 {
		return fmt.Errorf("these had changed, and nothing had told of it: %s", strings.Join(sent.Missed, ", "))
	}
	m.r.FilesBytes, m.r.FilesRead, m.r.FilesWhole = append(m.r.FilesBytes, sent.Bytes), append(m.r.FilesRead, sent.Read), sent.Whole
	return nil
}

// settleFiles copies the files while the container runs, then again what was written meanwhile, until that is little or does
// not get less.
func (m *move) settleFiles(ctx context.Context) error {
	for before, pass := int64(math.MaxInt64), 1; ; pass++ {
		if err := m.sendFiles(ctx); err != nil {
			return err
		}
		if !m.filesWorthMore(before) || pass == mostPasses {
			return nil
		}
		before = m.lastFiles()
	}
}

// lastFiles is how much the last pass over the files sent.
func (m *move) lastFiles() int64 { return m.r.FilesBytes[len(m.r.FilesBytes)-1] }

// filesWorthMore says whether another pass would leave less for the pause. Large files that have to be read as a whole each time
// are read in the pause anyway, and one more time before it would only take long.
func (m *move) filesWorthMore(before int64) bool {
	return m.r.FilesWhole <= muchWhole && worthMore(m.lastFiles(), before)
}

// worthMore says whether files should be copied once more after a pass that sent so many bytes, and one before it.
func worthMore(now, before int64) bool { return now > fewBytes && now < before/4*3 }

const (
	page       = 4096
	fewPages   = 8 << 20 / page // not worth another round
	mostRounds = 8
	fewBytes   = 64 << 20 // of files, not worth another pass
	mostPasses = 5
	muchWhole  = 256 << 20
	mostTries  = 3
)

// sendMemory copies the memory while the container runs, then again what it wrote meanwhile, until a round is small or does
// not get smaller. It begins with round first, and returns the number of the round that is left for the pause.
func (m *move) sendMemory(ctx context.Context, first int) (int, error) {
	ctx, over := m.j.Machine.whileUp(ctx) // each round holds the program for a moment, and that should not get long because nobody answers
	defer over()
	before, topped := ckpt.Dumped{}, false
	for round := first; ; round++ {
		d, err := m.dump(ctx, round, false)
		if err != nil {
			return 0, err
		}
		m.r.Rounds = append(m.r.Rounds, Round{d.Pages, float64(d.FrozenUS) / 1000})
		m.Say("memory, round %d: %s, with a stop of %.0f ms", round+1, size(int64(d.Pages)*page), float64(d.FrozenUS)/1000)
		if d.Pages <= fewPages || round-first+1 >= mostRounds || round > first && d.Pages > before.Pages*3/4 {
			if topped {
				return round + 1, nil
			}
			// What the rounds have freed went back to the machine's host. So all its free memory is fetched once more, or the
			// restore would get some that is not there. That takes a while, and a last round makes up for it.
			topped = true
			if err := m.agent.Call(ctx, "warm", wire.Warm{Bytes: math.MaxInt64, Leave: 96 << 20, Need: m.needs()}, nil); err != nil {
				return 0, err
			}
		}
		before = d
	}
}

func processes(n int) string {
	if n == 1 {
		return "1 process"
	}
	return fmt.Sprint(n, " processes")
}

// needs is how much memory the processes will take in the machine, with their page tables, and CRIU while it makes them.
func (m *move) needs() int64 { return m.c.Memory - m.c.Shared + m.c.Memory/64 + 64<<20 + m.c.Making }

func (m *move) pause(ctx context.Context) (since time.Time, err error) {
	if err := m.c.goodMoment(ctx, 10*time.Second); err != nil {
		return time.Now(), err
	}
	since = time.Now()
	if err := pause(ctx, m.c.ID); err != nil {
		return since, err
	}
	others, err := m.c.strangers()
	if err != nil {
		return since, err
	}
	if len(others) > 0 {
		return since, fmt.Errorf("%w: %s", errStrangers, strings.Join(others, ", "))
	}
	_, unaccepted, _, err := m.c.connections()
	if err == nil && unaccepted > 0 {
		err = errUnaccepted
	}
	if err == nil {
		err = m.landed(ctx, m.HeldAtMost)
	}
	return since, err
}

// goodMoment waits until all processes can be stopped at once. One that waits for the disk cannot be stopped before the disk is
// done, and all others would stand still for it meanwhile. So this tries it, for 20 ms at most, and lets them run again.
// Here it is Docker that stops them. When CRIU does, before each round of copying, it goes about it the same way: patch 0009.
func (c *container) goodMoment(ctx context.Context, patience time.Duration) error {
	dir, rest := filepath.Join("/sys/fs/cgroup", c.Cgroup), 30*time.Millisecond
	for end := time.Now().Add(patience); time.Now().Before(end); rest = min(2*rest, 500*time.Millisecond) {
		began, stopped := time.Now(), false
		if err := os.WriteFile(dir+"/cgroup.freeze", []byte("1"), 0); err != nil {
			return err
		}
		for !stopped && time.Since(began) < 20*time.Millisecond {
			events, err := os.ReadFile(dir + "/cgroup.events")
			if stopped = strings.Contains(string(events), "frozen 1"); err != nil {
				break
			}
			if !stopped {
				time.Sleep(time.Millisecond)
			}
		}
		if err := c.thaw(); err != nil || stopped {
			return err
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(rest):
		}
	}
	return nil // there may be no better one
}

// copyLast sends what is left, memory and files side by side, while nothing in the container moves.
func (m *move) copyLast(ctx context.Context, round int) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	files, began := make(chan error, 1), time.Now()
	go func() {
		err := m.sendFiles(ctx)
		m.r.Copy.FilesMS = time.Since(began).Milliseconds()
		if err != nil {
			cancel(err)
		}
		files <- err
	}()
	d, err := m.dump(ctx, round, true)
	m.r.Copy.MemoryMS = time.Since(began).Milliseconds()
	if err == nil {
		m.r.Rounds = append(m.r.Rounds, Round{d.Pages, 0})
		err = m.stream(ctx, wire.Files{Images: true, Round: round}, func(w io.Writer) error {
			images, err := mirror.Open(m.c.images(round))
			if err != nil {
				return err
			}
			defer images.Root.Close()
			_, err = mirror.NewSender(images).Pass(w, nil)
			return err
		})
		m.r.Copy.ImagesMS = time.Since(began).Milliseconds() - m.r.Copy.MemoryMS
	}
	if err != nil {
		cancel(err)
	}
	return errors.Join(err, <-files)
}
