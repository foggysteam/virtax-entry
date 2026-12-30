package mover

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/mirror"
	"transplant/internal/run"
	"transplant/internal/wire"
)

// patience is for how long forward asks a machine that does not answer.
var patience = 15 * time.Second

// forward finishes a move after the commit. It may be repeated.
func (j *journal) forward(ctx context.Context) error {
	c := &j.Container
	if err := c.lead(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	var err error
	for {
		up, done := j.Machine.whileUp(ctx)
		now := j.Machine.client().Call(up, "release", wire.Which{Move: j.Machine.Mark}, nil)
		done()
		if now == nil {
			c.remember(context.WithoutCancel(ctx))
			return c.letAsk(context.WithoutCancel(ctx))
		}
		if err == nil || ctx.Err() == nil { // the last one may only say that the time is over
			err = now
		}
		if j.neverSpoke(ctx) {
			return fmt.Errorf("%w: %w", errNeverSpoke, err)
		}
		if ctx.Err() != nil {
			return fmt.Errorf("the copy was heard, or may have been, so the original does not go on for it. If machine %[1]s is stopped, start it. If it will never run again: transplant recover %[2]s --original. Then %[2]s goes on with what it had when it was stopped: %[3]w", j.Machine.Name, c.Name, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

var errNeverSpoke = errors.New("the machine ended right after the commit, and nothing was ever heard from the copy")

// undo gives the connection back to the original and removes every trace of the move. It may be repeated, and it does not
// matter how far the move had come, as long as it was not committed.
func (j *journal) undo(ctx context.Context, say func(string, ...any)) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	c := &j.Container
	if err := fails("undo"); err != nil {
		return err
	}
	who, err := j.owner(ctx)
	if err != nil {
		return err
	}
	if who.left() {
		return errors.New("the move was committed: the copy has the connection, and the original may not have it back")
	}
	if j.Step == "commit" || j.Step == "release" {
		// Nothing was ever heard from the copy, but the machine may say that it was released all the same. So the journal has to know
		// better before the original runs. Whoever reads it later, when the gate is gone, would believe the machine.
		was := j.Step
		j.Step = "taken back"
		if err := j.write(); err != nil {
			j.Step = was
			// The disk may be full. The original does not have to wait for that if the machine itself says that it was never released.
			var s wire.Status
			if was != "commit" || j.Machine.client().Call(ctx, "status", struct{}{}, &s) != nil || s.Released && s.Move == j.Machine.Mark {
				return err
			}
			say("the journal cannot be written (%v). The machine says that it was never released, so %s goes on without that", err, c.Name)
		}
	}
	i, err := inspect(ctx, c.ID)
	gone := errors.Is(err, errNotThere)
	if err != nil && !gone {
		return err
	}
	alive := i.State.Running && i.State.Pid == c.PID
	if alive {
		if i.State.Paused {
			// A CRIU that was killed leaves the container thawed, whatever Docker thinks. It must not run before all is well.
			if err := os.WriteFile(filepath.Join("/sys/fs/cgroup", c.Cgroup, "cgroup.freeze"), []byte("1"), 0); err != nil {
				return err
			}
		}
		mended, err := c.mend()
		if err != nil {
			return err
		}
		if mended > 0 {
			say("mended %d sockets that a killed CRIU had left in repair mode", mended)
		}
	}
	if err := c.reopen(ctx); err != nil {
		return err
	}
	if alive {
		if err := j.resume(ctx); err != nil {
			return err
		}
	}
	if !c.OneTime && !gone {
		if !alive {
			c.thaw() // it ended, and Docker cannot start it again while its cgroup is frozen
		}
		if err := setRestart(ctx, c.ID, c.Restart); err != nil {
			return err
		}
		// Docker did not start it again if it ended while its policy was set aside, or could not, and then it names an error.
		// If Docker only finds out from now on, it does.
		setAside, p := i.HostConfig.RestartPolicy.Name == "no", c.Restart.Name
		if i, err = inspect(ctx, c.ID); err != nil {
			return err
		}
		if s := i.State; (setAside || s.Error != "") && !s.Running && !s.Restarting && (p == "always" || p == "unless-stopped" || p == "on-failure" && s.ExitCode != 0) {
			say("%s: it ended during the move, with exit code %d. It is started again, as its restart policy %s wants", c.Name, s.ExitCode, p)
			if err := engine(ctx, "POST", "/containers/"+c.ID+"/start", nil, nil); err != nil {
				return err
			}
		}
	}
	j.settle(say)
	if err := j.Machine.giveUp(ctx); err != nil {
		say("machine %s: %v", j.Machine.Name, err)
	}
	os.RemoveAll(c.scratch())
	if j.Mover == os.Getpid() {
		die("undo", "after")
	}
	return c.remove()
}

// settle writes down that the original goes on, if the journal on the disk may still say "commit". Whoever reads that when the gate is gone
// asks the machine, and that is about to be removed. It is only for that case, so a full disk is no reason to stop.
func (j *journal) settle(say func(string, ...any)) {
	if j.Step != "commit" && !j.ahead {
		return
	}
	j.Step, j.ahead = "taken back", false
	if err := j.write(); err != nil {
		say("%s: the journal cannot be written: %v", j.Container.Name, err)
	}
}

// resume lets the original run. A pause that was on its way to Docker when the mover died can still arrive, so it looks twice.
func (j *journal) resume(ctx context.Context) error {
	for quiet := 0; quiet < 2; {
		i, err := inspect(ctx, j.Container.ID)
		if err != nil {
			return err
		}
		if i.State.Paused {
			if err := unpause(ctx, j.Container.ID); err != nil {
				return err
			}
			j.runs = time.Now()
			quiet = 0
			continue
		}
		// A CRIU that was killed while it stopped the processes for a round of copying leaves them stopped, and Docker knows
		// nothing of it.
		if err := j.Container.thaw(); err != nil {
			return err
		}
		if quiet++; quiet < 2 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	return nil
}

// Original ends a move that nobody can end any more, because its machine will never run again. The one who calls this knows that. Then the
// original goes on, with what it had when it was stopped. If the move can still end as others do, or virtax says that the machine is not
// down, that counts, and not the caller.
func Original(ctx context.Context, name string, sure bool, say func(string, ...any)) error {
	for _, dir := range Journals() {
		j, err := readJournal(dir)
		if err != nil {
			return err
		}
		if j.Container.Name != name {
			continue
		}
		stopped := j.Boot != bootID() || j.Lost // by a restart of this host, or this was called before and cut off
		if j.Step != "done" {
			if err = Recover(ctx, dir, say); err != nil {
				if err = believe(ctx, dir, sure, err, say); err == nil {
					err, stopped = Recover(ctx, dir, say), true
				}
			}
			if err != nil {
				return err
			}
		}
		if now, err := readJournal(dir); err == nil && now.Step == "done" {
			return fmt.Errorf("%s has moved, and goes on in machine %s. Its original does not", name, now.Machine.Name)
		} else if err == nil {
			return fmt.Errorf("a move of %s is under way", name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		i, err := inspect(ctx, j.Container.ID)
		if err != nil {
			return fmt.Errorf("the original of %s: %w", name, err)
		}
		if i.State.Running {
			return nil
		}
		if !stopped {
			say("%s: the original goes on, but it has ended by itself since, with exit code %d. To run it again: docker start %s", name, i.State.ExitCode, name)
			return nil
		}
		say("%s: the original is started, whatever its restart policy says", name)
		return engine(ctx, "POST", "/containers/"+j.Container.ID+"/start", nil, nil)
	}
	return fmt.Errorf("no move of %s is known", name)
}

// believe takes somebody's word that the machine of a move will never run again. stuck is why the move could not end without that. virtax may
// know better, and so may the machine itself. If virtax cannot be asked, that has to be sure.
func believe(ctx context.Context, dir string, sure bool, stuck error, say func(string, ...any)) error {
	held, err := lock(dir, 10*time.Second)
	if err != nil {
		return errors.Join(stuck, err)
	}
	defer held.Close()
	j, err := readJournal(dir)
	if err != nil {
		return errors.Join(stuck, err)
	}
	who, err := j.owner(ctx)
	if unsure := errors.Is(err, errUnknown); !unsure && (err != nil || !who.left()) || j.Step == "done" {
		return stuck // for another reason
	}
	x := j.Machine
	now, err := x.phase(ctx)
	if err == nil && now != "stopped" {
		return fmt.Errorf("virtax says that machine %[1]s is %[2]s. So it may still say whether %[3]s has moved, and it may have what clients were told since then. If it is to be given up all the same, stop it before: vx machine stop %[4]s --force. Without that: %[5]w", x.Name, now, j.Container.Name, x.ID, stuck)
	}
	if err != nil && !sure && !x.gone(ctx) {
		return fmt.Errorf("virtax cannot say whether machine %[1]s runs: %[2]w. If it does, it may have what clients were told, and that would be lost. If you know that it does not, and never will again: transplant recover %[3]s --original --yes. Without that: %[4]w", x.Name, err, j.Container.Name, stuck)
	}
	soon, enough := context.WithTimeout(ctx, 3*time.Second)
	defer enough()
	if x.client().Call(soon, "status", struct{}{}, new(wire.Status)) == nil {
		return fmt.Errorf("machine %s answers, so it is not lost: transplant recover. Until now: %w", x.Name, stuck)
	}
	say("%s: machine %s is given up. If the copy in it has done anything, that is lost", j.Container.Name, x.Name)
	j.Step, j.Lost = "taken back", true
	if err := j.write(); err != nil || !who.left() {
		return err
	}
	return j.Container.takeBack(ctx, true) // until then the gate counts, and this can be done again
}

// Recover ends a move whose mover was killed: forward if it was committed, back if not. dir is where its journal is.
func Recover(ctx context.Context, dir string, say func(string, ...any)) error {
	j, err := readJournal(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if j.Boot == bootID() && j.Mover != os.Getpid() && j.Since != "" && Started(j.Mover) == j.Since {
		say("%s: a move of it is under way", j.Container.Name)
		return nil
	}
	held, err := lock(dir, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil && j.Step == "done" { // no move, but a sleep or a way back
		if j.Leaving != decided && j.Leaving != gone { // that may take minutes, and nobody may write to the old files meanwhile
			if _, err := j.Container.keepOut(ctx, say); err != nil {
				say("%s: %v", j.Container.Name, err)
			}
		}
		if worked(dir) {
			held, err = lock(dir, 2*time.Second)
		}
		if err != nil && worked(dir) {
			say("%s: another transplant works on it", j.Container.Name)
			return nil
		} else if err != nil {
			held, err = lock(dir, 30*time.Second)
		}
	}
	for end := time.Now().Add(5 * time.Minute); err != nil && worked(dir); { // somebody else ends it, or drives this one
		if held, err = lock(dir, time.Second); err != nil && time.Now().After(end) {
			return err
		}
	}
	if err != nil {
		for _, pid := range holders(dir) {
			cut(pid, j.Machine.Agent)
			if asks(pid) {
				unix.Kill(pid, unix.SIGKILL)
			}
		}
		held, err = lock(dir, 15*time.Second)
	}
	if err != nil {
		for _, pid := range holders(dir) {
			say("process %d of the dead move does not end, so it is killed", pid)
			unix.Kill(pid, unix.SIGKILL)
		}
		if held, err = lock(dir, 5*time.Second); err != nil {
			return err
		}
	}
	defer held.Close()
	mirror.Unfollow((&j.Container).table())
	// Again, now that nobody else can write it.
	if j, err = readJournal(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	c := &j.Container
	who, err := j.owner(ctx)
	if err != nil {
		return err
	}
	if j.Boot != bootID() {
		return j.afterRestart(ctx, who, say)
	}
	if !who.left() {
		if j.Step == "taken back" {
			say("%s: the original goes on", c.Name)
		} else {
			say("%s: it had not moved yet. The original goes on", c.Name)
		}
		return j.undo(ctx, say)
	}
	if j.Step == "done" {
		return j.tend(ctx, say)
	}
	say("%s: stopped after the commit. The copy goes on", c.Name)
	if err := j.forward(ctx); errors.Is(err, errNeverSpoke) {
		say("%s: %v. The original goes on", c.Name, err)
		if err := c.takeBack(ctx, false); err != nil {
			return err
		}
		return j.undo(ctx, say)
	} else if err != nil {
		return err
	}
	c.endOriginal(ctx)
	j.Step = "done"
	if err := j.write(); err != nil {
		return err
	}
	return j.tend(ctx, say) // the gate may be gone, if the firewall was loaded anew
}

// asks says whether a process is a question to virtax about a machine, as whileUp asks them. When its mover is dead, nobody needs the answer,
// and it can take long to come.
func asks(pid int) bool {
	raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	words := strings.Split(string(raw), "\x00")
	return len(words) > 3 && filepath.Base(words[0]) == "vx" && words[1] == "machine" && (words[2] == "get" || words[2] == "update" && slices.Contains(words, "--name"))
}

// tend is for a move that is done: this host leads to the machine, and a sleep or a way back that was cut off ends.
func (j *journal) tend(ctx context.Context, say func(string, ...any)) error {
	c := &j.Container
	if j.Leaving == decided || j.Leaving == gone { // it needs no way through here any more
		return j.goOnLeaving(ctx, say)
	}
	// First, because the rest may have to wait, for virtax or for a network, and nobody may write to the old files meanwhile.
	there, err := c.keepOut(ctx, say)
	if err != nil {
		say("%s: %v", c.Name, err)
		there = true // or not. So nobody takes its place now
	}
	gate, err := c.holds(ctx)
	if err != nil {
		return err
	}
	again, renamed, err := c.newBridges(ctx)
	if err != nil {
		say("%s: nobody reaches it: %v", c.Name, err)
	}
	if again || !gate.left() {
		say("%s: it has moved, but this host's way to it was wiped. It is made again", c.Name)
		who := moved
		if j.Back != nil || j.Asleep != nil {
			who = quiet
		}
		if err := c.rebuild(ctx, j.Machine, who); err != nil {
			return fmt.Errorf("this host cannot lead to it, and tries again if transplant watch runs: %w", err)
		}
		gate = who
	} else if gate == moved {
		c.knock()
	}
	if c.Unsure = c.Unsure || again; renamed || again { // only now, because the disk may be full, and the names can be found again
		if err := j.write(); err != nil {
			say("%s: %v", c.Name, err)
		}
	}
	if !there {
		if err := c.guardPlace(ctx, say); err != nil {
			say("%s: %v", c.Name, err)
		}
	}
	switch {
	case j.Leaving == looking:
		say("%s: it was about to leave this host, and had not begun. It goes on as it is", c.Name)
		return j.stay(ctx)
	case j.Back != nil:
		return j.goOnBack(ctx, say)
	case j.Asleep != nil && gate == quiet && Watched():
		return nil
	case j.Asleep != nil || gate == quiet:
		say("%s: it sleeps, or was about to, and nobody is there to wake it. It is woken now", c.Name)
		if err := j.wake(ctx); err != nil {
			return err
		}
	}
	return errors.Join(j.letIn(ctx), j.rename(ctx, say))
}

// rename tells the container's machine when its neighbours have other addresses or names than before, or there are others. The machine
// then forgets their hardware addresses, and has to ask for them.
func (j *journal) rename(ctx context.Context, say func(string, ...any)) error {
	if j.Container.Names == nil {
		return nil
	}
	now, err := j.Container.neighbours(ctx)
	if err != nil {
		return fmt.Errorf("its neighbours: %w", err)
	}
	same := maps.EqualFunc(now, j.Container.Names, slices.Equal)
	if same && !j.Container.Unsure {
		return nil
	}
	if err := j.Machine.client().Call(ctx, "names", now, nil); err != nil {
		return err
	}
	if !same {
		say("%s: its neighbours have changed, and it finds them by their names again", j.Container.Name)
	}
	j.Container.Names, j.Container.Unsure = now, false
	return j.write()
}

// thaw lets the processes run, whoever stopped them.
func (c *container) thaw() error {
	err := os.WriteFile(filepath.Join("/sys/fs/cgroup", c.Cgroup, "cgroup.freeze"), []byte("0"), 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// afterRestart is for a move that this host's own restart cut off. The original's memory is gone with it.
func (j *journal) afterRestart(ctx context.Context, who owner, say func(string, ...any)) error {
	c := &j.Container
	if who.left() && (j.Leaving == decided || j.Leaving == gone) {
		return j.goOnLeaving(ctx, say)
	}
	if who.left() {
		say("%s: this host has restarted since it moved. The copy in machine %s (%s) goes on, and this host leads to it again", c.Name, j.Machine.Name, j.Machine.Address)
		j.Step, j.Boot = "done", bootID()
		if err := j.write(); err != nil { // the disk may be full, and that is no reason to leave its clients alone
			say("%s: %v", c.Name, err)
		}
		return j.tend(ctx, say)
	}
	say("%s: this host restarted during the move. Its restart policy is set back", c.Name)
	if _, err := inspect(ctx, c.ID); err != nil && !errors.Is(err, errNotThere) {
		return err // Docker is not up yet
	} else if err == nil && !c.OneTime {
		if err := setRestart(ctx, c.ID, c.Restart); err != nil {
			return err
		}
		if c.Restart.Name == "always" || c.Restart.Name == "unless-stopped" {
			if err := engine(ctx, "POST", "/containers/"+c.ID+"/start", nil, nil); err != nil {
				return err
			}
		}
	}
	j.settle(say)
	if err := j.Machine.giveUp(ctx); err != nil {
		say("machine %s: %v", j.Machine.Name, err)
	}
	return c.remove()
}

// Unfinished says whether the process with this number left a move behind that did not end.
func Unfinished(mover int) bool {
	return slices.ContainsFunc(Journals(), func(dir string) bool {
		j, err := readJournal(dir)
		return err == nil && j.Mover == mover && j.Step != "done"
	})
}

// Moved says whether a move had ended well before the process that did it was gone. The number alone could be that of an earlier one.
func Moved(mover int, since string) bool {
	return slices.ContainsFunc(Journals(), func(dir string) bool {
		j, err := readJournal(dir)
		if err != nil || j.Mover != mover || j.Since != since || j.Step != "done" {
			return false
		}
		mirror.Unfollow(j.Container.table()) // it may have been killed before it did that itself
		return true
	})
}

// RecoverOf ends the move that the process with this number did, if it left one behind.
func RecoverOf(ctx context.Context, mover int, say func(string, ...any)) error {
	for _, dir := range Journals() {
		if j, err := readJournal(dir); err == nil && j.Mover == mover && j.Step != "done" {
			return Recover(ctx, dir, say)
		}
	}
	return nil
}

// Journals are the directories of moves that are under way, dead or done.
func Journals() []string {
	paths, _ := filepath.Glob(filepath.Join(journals, "*", "journal.json"))
	for i := range paths {
		paths[i] = filepath.Dir(paths[i])
	}
	return paths
}

type Report struct {
	Container string
	Owner     string
	Step      string
	Machine   string
	MachineID string `json:",omitempty"` // what vx calls it by
	Address   string
	Warning   string `json:",omitempty"`
	Copy      wire.Status
	CopyError string        `json:",omitempty"`
	Asleep    *time.Time    `json:",omitempty"` // since when
	Rest      time.Duration `json:",omitempty"`
	Points    []Point       `json:",omitempty"`
	Forks     []Fork        `json:",omitempty"`

	Open    map[string]string `json:",omitempty"` // its ports, and the addresses that lead straight to its machine
	Clients *wire.Clients     `json:",omitempty"` // by which way they come
}

// Look says who has each container's connection now.
func Look(ctx context.Context) ([]Report, error) {
	all := []Report{}
	for _, dir := range Journals() {
		j, err := readJournal(dir)
		if err != nil {
			return nil, err
		}
		who, err := j.owner(ctx)
		if err != nil {
			who = owner(err.Error())
		}
		r := Report{Container: j.Container.Name, Owner: string(who), Step: j.Step, Machine: j.Machine.Name, MachineID: j.Machine.ID, Address: j.Machine.Address}
		r.Rest = j.Rest
		if i, err := j.Container.second(ctx); err == nil && who.left() && len(i.NetworkSettings.Networks) > 0 {
			r.Warning = "another container runs in its place in Docker, with the files from before the move: " + strings.TrimPrefix(i.Name, "/")
		}
		switch {
		case j.Back != nil:
			r.Warning = "it is on its way back to a point. If nobody works on that any more: transplant recover"
		case j.Leaving != "":
			r.Warning = "it is about to leave this host. If nobody works on that any more: transplant recover"
		}
		if j.Asleep != nil {
			r.Asleep = &j.Asleep.Since
		} else if err := j.Machine.client().Call(ctx, "status", struct{}{}, &r.Copy); err != nil {
			r.CopyError = err.Error()
		} else if r.Copy.Running && who == moved {
			if now := (wire.Clients{}); j.Machine.client().Call(ctx, "clients", struct{}{}, &now) == nil {
				r.Clients = &now
			}
		}
		if doors, _ := j.Container.doors(ctx); len(doors) > 0 {
			r.Open = addressesOf(doors)
		}
		// They are virtax's to know. If it does not answer, all else is still worth telling.
		r.Points, _ = pointsOf(ctx, j.Container.ID)
		r.Forks, _ = forksOf(ctx, j.Container.ID)
		all = append(all, r)
	}
	return append(all, stayed(ctx, all)...), nil
}

// stayed finds the containers that are still in Docker here and have forks.
func stayed(ctx context.Context, known []Report) (more []Report) {
	var machines struct{ Machines []thing }
	if vx(ctx, &machines, "machine", "list") != nil {
		return nil
	}
	seen := map[string]bool{}
	for _, m := range machines.Machines {
		id := m.Labels["transplant-of"]
		if m.Labels["transplant-fork"] == "" || seen[id] {
			continue
		}
		seen[id] = true
		i, err := inspect(ctx, id)
		if err != nil || slices.ContainsFunc(known, func(r Report) bool { return "/"+r.Container == i.Name }) {
			continue
		}
		forks, _ := forksOf(ctx, i.ID)
		more = append(more, Report{Container: strings.TrimPrefix(i.Name, "/"), Owner: string(original), Forks: forks})
	}
	return more
}

// addressIsFree finds a trap: when somebody removes the original of a finished move from Docker, Docker gives its address to
// the next container. But the address belongs to the copy, and this host keeps everybody else away from it.
func (c *container) addressIsFree(ctx context.Context) error {
	for _, dir := range Journals() {
		j, err := readJournal(dir)
		if err != nil || j.Container.ID == c.ID {
			continue
		}
		for _, theirs := range j.Container.Links {
			for _, l := range c.Links {
				if l.ip() == theirs.ip() && l.Bridge == theirs.Bridge {
					return fmt.Errorf("its address %s still belongs to %s, which moved to machine %s, and whose container was then removed from Docker. Run: transplant forget %s", l.ip(), j.Container.Name, j.Machine.Name, j.Container.Name)
				}
			}
		}
	}
	return nil
}

// Free ends the old copy in Docker of a container that has moved, which still holds its memory, and a stand-in takes its
// place. Docker forgets then what it translated for the old copy, so connections that came in by a published port end.
func Free(ctx context.Context, name string, say func(string, ...any)) error {
	j, held, err := find(ctx, name)
	if err != nil {
		return err
	}
	defer held.Close()
	c := &j.Container
	i, err := inspect(ctx, c.ID)
	if err != nil && !errors.Is(err, errNotThere) {
		return err
	}
	if i.State.Running {
		if err := engine(ctx, "POST", "/containers/"+c.ID+"/kill", nil, nil); err != nil {
			return err
		}
		if err := engine(ctx, "POST", "/containers/"+c.ID+"/wait", nil, nil); err != nil {
			return err
		}
	}
	triedBefore.Delete(c.ID)
	if there, err := c.keepOut(ctx, say); err != nil || there {
		return err
	}
	return c.guardPlace(ctx, say)
}

// Forget removes what is left on this host of a finished move: the old copy, its gate and its journal. After it, this host
// no longer leads the container's address to the machine, so if there is a machine, somebody has to be sure of it.
func Forget(ctx context.Context, name string, sure bool) error {
	for _, dir := range Journals() {
		j, err := readJournal(dir)
		if err != nil {
			return err
		}
		c := &j.Container
		if c.Name != name {
			continue
		}
		held, err := lock(dir, 10*time.Second)
		if err != nil {
			return err
		}
		defer held.Close()
		who, err := j.owner(ctx)
		if err != nil {
			return err
		}
		if !who.left() {
			return fmt.Errorf("%s has not moved", name)
		}
		there, err := list(ctx, "machine", j.Machine.label())
		if !sure && err != nil {
			return err
		} else if !sure && (len(there) > 0 || j.Back != nil) {
			return fmt.Errorf("clients may reach %[1]s by way of this host. If it forgets %[1]s, they lose it, now and for good, and %[1]s reaches nobody. The machine %[2]s goes on, with all that it holds. If you want that: transplant forget %[1]s --yes. If %[1]s is to go on without this host: transplant leave %[1]s. To get only the memory of the old copy back: transplant free %[1]s", name, j.Machine.Name)
		}
		if who == quiet && len(there) > 0 {
			if err := j.tend(ctx, func(string, ...any) {}); err != nil || j.Leaving == gone {
				return err
			}
			if err := j.wake(ctx); err != nil {
				return err
			}
		}
		if err == nil && len(there) == 0 { // and nothing is left that they could lead to
			if err := remove(ctx, c.opened(), "port"); err != nil {
				return err
			}
		}
		return j.letGo(ctx)
	}
	return fmt.Errorf("no move of %s is known", name)
}

// letGo removes all that this host keeps for a container that has moved: the old copy, the gate, the tunnels and the journal.
func (j *journal) letGo(ctx context.Context) error {
	c := &j.Container
	// The original first. As long as it exists, the gate has to keep it silent.
	if err := discard(ctx, c.ID); err != nil {
		return err
	}
	if err := c.reopen(ctx); err != nil {
		return err
	}
	if err := discard(ctx, c.standInName()); err != nil {
		return err
	}
	for _, l := range c.Links {
		run.Out(ctx, "ip", "neigh", "del", l.ip(), "dev", l.Bridge)
	}
	if !j.Machine.near() {
		if err := remove(ctx, j.Machine.label(), "port"); err != nil {
			return err
		}
	}
	os.RemoveAll(c.scratch())
	written(ctx)
	return c.remove()
}

// written waits until what was removed is gone from this host's disks too. If the power fails before that, Docker finds its record of the old copy
// again, without its files, and stumbles over it. The journal goes after that, because as long as it is there, recover puts such things right.
// A disk that is that slow holds up nobody for longer: it is a program of its own, so nobody has to wait for its end.
func written(ctx context.Context) {
	sync, done := exec.Command("sync"), make(chan error, 1)
	if sync.Start() != nil {
		return
	}
	go func() { done <- sync.Wait() }()
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(20 * time.Second):
	}
}
