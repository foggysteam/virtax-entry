// Package land is the side of a move that runs inside the machine.
package land

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

var base = "/var/lib/transplant" // all that this machine keeps

const (
	pidFile = "/run/transplant.pid" // the moved container's first process
)

// Init is the machine's command, so its process 1. It keeps the agent running, collects what ends, and ends as the moved
// container ends: with its exit code.
func Init() int {
	unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0)
	os.Remove(pidFile)
	var stopping atomic.Bool
	var restart policy
	since := time.Now()
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, unix.SIGTERM, unix.SIGINT)
	go func() {
		for s := range signals {
			stopping.Store(true)
			if pid := containerPID(); pid > 0 {
				unix.Kill(pid, stopSignal(s.(unix.Signal)))
			} else {
				os.Exit(0)
			}
		}
	}()
	agent := startAgent()
	for {
		var status unix.WaitStatus
		pid, err := unix.Wait4(-1, &status, 0, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "transplant:", err)
			time.Sleep(time.Second)
			agent = startAgent()
			continue
		}
		if status.Stopped() || status.Continued() {
			continue
		}
		switch pid {
		case agent:
			fmt.Fprintln(os.Stderr, "transplant: the agent ended, starting it again")
			time.Sleep(200 * time.Millisecond)
			agent = startAgent()
		case containerPID():
			code := status.ExitStatus()
			if status.Signaled() {
				code = 128 + int(status.Signal())
			}
			wait, again := restart.again(code, time.Since(since))
			if stopping.Load() || !again {
				return code
			}
			fmt.Fprintf(os.Stderr, "transplant: the container ended with code %d, and starts again in %s\n", code, wait)
			os.Remove(pidFile)
			time.Sleep(wait)
			if stopping.Load() {
				return code
			}
			since = time.Now()
			unix.Kill(agent, unix.SIGKILL) // a new agent finds a container that should run and does not
		}
	}
}

func startAgent() int {
	self, err := os.Executable()
	if err != nil {
		self = "/proc/self/exe"
	}
	cmd := exec.Command(self, "agent")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "transplant: cannot start the agent:", err)
		return -1
	}
	return cmd.Process.Pid
}

func containerPID() int {
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		return -1
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return -1
	}
	return pid
}
