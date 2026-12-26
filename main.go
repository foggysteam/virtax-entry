// Transplant moves a running Docker container into a virtax machine without stopping it: the same processes, the same memory,
// the same open connections.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"transplant/internal/land"
	"transplant/internal/mover"
)

const usage = `transplant move CONTAINER    move a running container into a new virtax machine
transplant recover           end moves whose mover was killed: forward if they were committed, back if not
transplant status            who has each container's connection now
transplant forget CONTAINER  after a move: remove the old copy and what this host keeps for it

Run "transplant move -h" for the flags. Everything runs as root on the host where the container is.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "move":
		err = move(os.Args[2:])
	case "recover":
		err = recoverAll()
	case "status":
		var all []mover.Report
		if all, err = mover.Look(context.Background()); err == nil {
			print(all)
		}
	case "forget":
		if len(os.Args) != 3 {
			err = errors.New("forget needs the container's name")
		} else {
			err = mover.Forget(context.Background(), os.Args[2])
		}
	case "land":
		os.Exit(land.Init())
	case "agent":
		err = land.Agent()
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "transplant:", err)
		os.Exit(1)
	}
}

func print(v any) {
	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	out.Encode(v)
}

func recoverAll() error {
	var errs []error
	for _, dir := range mover.Journals() {
		errs = append(errs, mover.Recover(context.Background(), dir, say(time.Now())))
	}
	return errors.Join(errs...)
}

func say(began time.Time) func(string, ...any) {
	return func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "%7.2fs  %s\n", time.Since(began).Seconds(), fmt.Sprintf(format, args...))
	}
}

// bytes reads a size such as 512M or 2G.
func bytes(text string) (int64, error) {
	shift := 0
	switch {
	case strings.HasSuffix(text, "G"):
		shift = 30
	case strings.HasSuffix(text, "M"):
		shift = 20
	}
	n, err := strconv.ParseInt(strings.TrimRight(text, "GM"), 10, 64)
	return n << shift, err
}

func move(args []string) error {
	o := mover.Options{Say: say(time.Now())}
	flags := flag.NewFlagSet("move", flag.ExitOnError)
	flags.BoolVar(&o.Rehearse, "rehearse", false, "do all of it but the last step, say how long it would hold the container still, and let the original go on")
	flags.DurationVar(&o.HeldAtMost, "held-still-at-most", 30*time.Second, "give the move up if the container would stand still longer")
	flags.StringVar(&o.Machine, "name", "", "the machine's name (default: the container's, and six letters)")
	flags.StringVar(&o.Network, "network", "transplant", "the virtax network the machine joins, made if it does not exist")
	flags.IntVar(&o.CPUs, "cpus", 2, "the machine's processors")
	memory := flags.String("memory", "", "the machine's memory, such as 2G (default: twice what the container uses, and at least 1G)")
	flags.BoolVar(&o.NoPrecopy, "no-precopy", false, "copy the memory only while the container stands still")
	flags.BoolVar(&o.FullSpeed, "full-speed", false, "copy the files as fast as they go, even if the container has to wait for the disk meanwhile")
	flags.BoolVar(&o.CopyShared, "copy-shared", false, "move even if another running container uses the same volume: each then has its own copy")
	flags.BoolVar(&o.OtherCPU, "other-cpu", false, "move even if the machine's processor can do less than this host's")
	flags.StringVar(&o.CRIU, "criu", "", "the patched CRIU (default: the file criu next to this program)")
	flags.StringVar(&o.Range, "range", "", "if this host is no virtax worker: the range of public ports to reach the machine through (default: the first)")
	flags.StringVar(&o.As, "as", "", "if this host is no virtax worker: its address as virtax sees it, when that is not its own, as behind NAT")
	flags.StringVar(&o.To, "to", "", "do not make a machine: use the one at this address, where transplant land runs already")
	flags.StringVar(&o.TokenFile, "token-file", "", "with -to: the file that holds the agent's token")
	asJSON := flags.Bool("json", false, "print the measurements as JSON")
	// The container's name may stand before the flags or after them.
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		o.Container, args = args[0], args[1:]
	}
	flags.Parse(args)
	if o.Container == "" {
		o.Container = flags.Arg(0)
	}
	if o.Container == "" {
		return errors.New("move needs the container's name")
	}
	if *memory != "" {
		n, err := bytes(*memory)
		if err != nil {
			return fmt.Errorf("-memory: %w", err)
		}
		o.Memory = n
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if o.CRIU == "" {
		o.CRIU = filepath.Join(filepath.Dir(self), "criu")
	}
	signal.Ignore(syscall.SIGPIPE) // when nobody reads any more what is said here, the move still has to end well
	if os.Getenv("TRANSPLANT_WORKER") == "" {
		return guard(self)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	r, err := mover.Move(ctx, o)
	if r != nil && *asJSON {
		print(r)
	}
	return err
}

// guard lets a second process do the move, and cleans up if that one is killed. If both are killed at once, transplant
// recover does the same later.
func guard(self string) error {
	// If memory runs out during a move, the kernel should not pick the mover, or a CRIU at work in the container.
	os.WriteFile("/proc/self/oom_score_adj", []byte("-1000"), 0)
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	cmd := exec.Command(self, os.Args[1:]...)
	cmd.Env = append(os.Environ(), "TRANSPLANT_WORKER=1")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so that Ctrl-C reaches it once, from here
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		for s := range signals {
			cmd.Process.Signal(s)
		}
	}()
	err := cmd.Wait()
	var ended *exec.ExitError
	if !errors.As(err, &ended) {
		return err
	}
	if ended.Exited() && ended.ExitCode() == 1 {
		os.Exit(1) // it has said why, and has cleaned up
	}
	fmt.Fprintln(os.Stderr, "transplant: the mover was killed:", ended)
	if err := mover.RecoverOf(context.Background(), cmd.Process.Pid, say(time.Now())); err != nil {
		return err
	}
	os.Exit(3)
	return nil
}
