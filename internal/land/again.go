package land

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/run"
)

// begin is startAgain, again and again until it goes through. What stood in the way may pass, such as a disk that is still busy.
func (a *agent) begin(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx) // whoever asked for it may be gone before it goes through
	err := a.startAgain(ctx)
	if err != nil && !a.down {
		go func() {
			for wait := time.Second; ; wait = min(2*wait, time.Minute) {
				time.Sleep(wait)
				a.mu.Lock()
				if a.down {
					if err := a.startAgain(ctx); err != nil {
						fmt.Fprintln(os.Stderr, "transplant: the container does not start yet:", err)
					} else {
						a.down = false
						if a.state.Released {
							a.openPorts()
						}
					}
				}
				down := a.down
				a.mu.Unlock()
				if !down {
					return
				}
			}
		}()
	}
	a.down = err != nil
	return err
}

// startAgain starts the container from its files, as docker start would: after it ended and its restart policy wants it
// back, and when the machine was stopped, or its power went, and it starts again.
func (a *agent) startAgain(ctx context.Context) error {
	s := a.state
	own := ownAddress()
	for end := time.Now().Add(20 * time.Second); own == "" && time.Now().Before(end); own = ownAddress() {
		time.Sleep(50 * time.Millisecond)
	}
	if own == "" {
		return errors.New("this machine has no address")
	}
	if own != s.Machine {
		// A machine made from a copy of the disk. Like a fork, it must keep away from the original's clients.
		if err := errors.Join(a.nowFork(own), a.save()); err != nil {
			return err
		}
	}
	run.Out(ctx, "runc", "delete", "--force", s.Name)
	a.disconnect(ctx)
	unmount()
	if err := mounts(s.Prepare); err != nil {
		return err
	}
	_, _, sysctls, err := bundle(s.Prepare)
	if err != nil {
		return err
	}
	if err := makeCgroup(s.Cgroup); err != nil {
		return err
	}
	if err := network(ctx, s.Prepare, sysctls); err != nil {
		return err
	}
	if s.apart() {
		if err = a.forkNetwork(ctx); err == nil && s.Left { // the program is a new one, and has nothing left from before that could end
			s.Alone = true
			err = a.save()
		}
	} else {
		err = a.speak(ctx)
	}
	if err != nil {
		return err
	}
	if err := asks(ctx, s.Prepare, "3", "1000"); err != nil {
		return err
	}
	if err := a.answerNames(); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "runc", "--log", at("runc.log"), "run", "--detach", "--bundle", at("bundle"), "--pid-file", pidFile, s.Name)
	os.Remove(at("runc.log"))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		said, _ := os.ReadFile(at("runc.log"))
		return fmt.Errorf("runc run: %w: %s", err, run.Tail(string(said), 3))
	}
	return nil
}

// policy is Docker's restart policy, applied by process 1 of the machine.
type policy struct {
	wait  time.Duration
	tries int
}

// again says whether a container that ended has to be started again, and after how long. The waiting times are Docker's.
func (p *policy) again(code int, ran time.Duration) (time.Duration, bool) {
	raw, err := os.ReadFile(at("state.json"))
	var s state
	if err != nil || json.Unmarshal(raw, &s) != nil || !s.Released {
		return 0, false
	}
	if ran > 10*time.Second {
		p.wait, p.tries = 0, 0
	}
	switch {
	case s.Restart == "always" || s.Restart == "unless-stopped":
	case s.Restart == "on-failure" && code != 0 && (s.Retries == 0 || p.tries < s.Retries):
	default:
		return 0, false
	}
	p.tries++
	p.wait = min(max(100*time.Millisecond, 2*p.wait), time.Minute)
	return p.wait, true
}

// stopSignal is what the container wants to get when it is to stop. Not all end well on SIGTERM.
func stopSignal(got unix.Signal) unix.Signal {
	raw, err := os.ReadFile(at("state.json"))
	var s state
	if got == unix.SIGTERM && err == nil && json.Unmarshal(raw, &s) == nil && s.StopSignal > 0 {
		return unix.Signal(s.StopSignal)
	}
	return got
}
