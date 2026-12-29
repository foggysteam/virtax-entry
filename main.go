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

const usage = `transplant move CONTAINER         move a running container into a new virtax machine
transplant fork CONTAINER [FORK]  a second one in a machine, with the same memory and processes, on its own from now on.
                                  The first goes on where it is, in Docker or in its machine

For a container that has moved:
transplant point NAME [POINT]     keep it as it is at this moment, while it runs on
transplant points NAME            what it can go back to
transplant back NAME POINT        go back to a point, behind the same address
transplant drop NAME FORK|POINT   remove forks or points
transplant sleep NAME             put it away until somebody needs it, with its connections open
transplant wake NAME              wake it, and let it stay awake
transplant open NAME [PORT]       an address of its own on the new server, beside the old one
transplant leave NAME             once its clients use that: go on without this host, which can then be switched off
                                  (if it is a virtax worker itself: vx node drain first)
transplant free NAME              end the old copy in Docker, which still holds its memory
transplant forget NAME --yes      no longer lead its clients to its machine, and remove all that this host keeps for it

transplant status                 who has each container's connection now
transplant recover                end what was cut off: forward if it was committed, back if not
transplant recover NAME --original  if it cannot end, because its machine will never run again
transplant watch --install        do that by itself, also after this host has restarted, and wake those that sleep

"transplant move -h" and the like tell the flags. Everything runs as root on the host where the container is.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	args := os.Args[2:]
	commands := map[string]func([]string) error{
		"move": move, "point": point, "points": points, "back": back, "fork": fork, "drop": drop, "sleep": sleep, "wake": wake, "open": open, "leave": leave, "free": free, "forget": forget,
		"status": status, "watch": watch,
		"recover":  recovers,
		"agent":    func([]string) error { return land.Agent() },
		"land":     func([]string) error { os.Exit(land.Init()); return nil },
		"stand-in": func([]string) error { return mover.StandIn() },
	}
	command := commands[os.Args[1]]
	if command == nil {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := command(args); err != nil {
		fmt.Fprintln(os.Stderr, "transplant:", err)
		os.Exit(1)
	}
}

// parse reads the flags of a command, which may stand before its other words or after them.
func parse(flags *flag.FlagSet, args []string, least, most int, want string) (words []string, err error) {
	for {
		flags.Parse(args) // it ends the program if it cannot
		if args = flags.Args(); len(args) == 0 {
			break
		}
		words, args = append(words, args[0]), args[1:]
	}
	if len(words) < least || len(words) > most {
		return nil, fmt.Errorf("usage: transplant %s %s", flags.Name(), want)
	}
	return append(words, make([]string, max(0, min(most, 2)-len(words)))...), nil
}

func command(name string) (*flag.FlagSet, *bool) {
	flags := flag.NewFlagSet(name, flag.ExitOnError)
	return flags, flags.Bool("json", false, "print the result as JSON")
}

func point(args []string) error {
	flags, asJSON := command("point")
	words, err := parse(flags, args, 1, 2, "NAME [POINT]")
	if err != nil {
		return err
	}
	p, err := mover.Keep(context.Background(), words[0], words[1])
	if err != nil {
		return err
	}
	if *asJSON {
		print(p)
	} else {
		fmt.Printf("%s. To go back to it: transplant back %s %s\n", p.Name, words[0], p.Name)
	}
	return nil
}

func points(args []string) error {
	flags, asJSON := command("points")
	words, err := parse(flags, args, 1, 1, "NAME")
	if err != nil {
		return err
	}
	all, err := mover.Points(context.Background(), words[0])
	if err != nil {
		return err
	}
	if *asJSON {
		print(all)
		return nil
	}
	for _, p := range all {
		fmt.Printf("%-24s %s  %s ago\n", p.Name, p.Taken.Local().Format("2006-01-02 15:04:05"), time.Since(p.Taken).Round(time.Second))
	}
	return nil
}

func back(args []string) error {
	words, err := parse(flag.NewFlagSet("back", flag.ExitOnError), args, 2, 2, "NAME POINT")
	if err != nil {
		return err
	}
	onlyWhole()
	return mover.Back(context.Background(), words[0], words[1], say(time.Now()))
}

// onlyWhole is for what must not stop in the middle: not with Ctrl-C, and not when the terminal is gone.
func onlyWhole() {
	signal.Ignore(os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
}

func fork(args []string) error {
	o := mover.Options{Say: say(time.Now()), HeldAtMost: 30 * time.Second}
	flags, asJSON := command("fork")
	from := flags.String("point", "", "fork it as it was at this point (default: as it is now)")
	count := flags.Int("copies", 1, "how many")
	flags.BoolVar(&o.NoInternet, "no-internet", false, "let them open nothing to the outside: they only answer")
	memory := machineFlags(flags, &o)
	words, err := parse(flags, args, 1, 2, "NAME [FORK]")
	if err != nil {
		return err
	}
	if *count < 1 {
		return errors.New("--copies has to be 1 or more")
	}
	if o.Container, o.Machine = words[0], words[1]; *memory != "" {
		if o.Memory, err = bytes(*memory); err != nil {
			return fmt.Errorf("-memory: %w", err)
		}
	}
	return worked(&o, func(ctx context.Context) error {
		forks, err := mover.Copies(ctx, o, *from, *count)
		if *asJSON {
			print(forks)
		}
		return err
	})
}

// machineFlags are for a container that is still in Docker, and gets a machine.
func machineFlags(flags *flag.FlagSet, o *mover.Options) (memory *string) {
	flags.StringVar(&o.Network, "network", "transplant", "the virtax network the machine joins, made if it does not exist")
	flags.IntVar(&o.CPUs, "cpus", 2, "the machine's processors")
	memory = flags.String("memory", "", "the machine's memory, such as 2G (default: a quarter more than the container holds, 768M, and some for each process)")
	flags.BoolVar(&o.FullSpeed, "full-speed", false, "copy the files as fast as they go, even if the container has to wait for the disk meanwhile")
	flags.BoolVar(&o.CopyShared, "copy-shared", false, "copy even if another running container uses the same volume: each then has its own copy")
	flags.BoolVar(&o.OtherCPU, "other-cpu", false, "copy even if the machine's processor can do less than this host's")
	flags.StringVar(&o.CRIU, "criu", "", "the patched CRIU (default: the file criu next to this program)")
	flags.StringVar(&o.Range, "range", "", "if this host is no virtax worker: the range of public ports to reach the machine through (default: the first)")
	flags.StringVar(&o.As, "as", "", "if this host is no virtax worker: its address as virtax sees it, when that is not its own, as behind NAT")
	return memory
}

func drop(args []string) error {
	words, err := parse(flag.NewFlagSet("drop", flag.ExitOnError), args, 2, 1000, "NAME FORK|POINT...")
	if err != nil {
		return err
	}
	return mover.Drop(context.Background(), words[0], words[1:], say(time.Now()))
}

func sleep(args []string) error {
	flags := flag.NewFlagSet("sleep", flag.ExitOnError)
	after := flags.Duration("after", 0, "from now on, whenever it has had nothing to do for so long, such as 10m")
	must := flags.Bool("now", false, "even if a client waits for an answer")
	words, err := parse(flags, args, 1, 1, "NAME")
	if err != nil {
		return err
	}
	// Somebody has to listen by then. If it does not fall asleep after all, that one ends by itself.
	if err := watched(); err != nil {
		return fmt.Errorf("nobody would wake it: %w", err)
	}
	onlyWhole()
	if err := mover.Sleep(context.Background(), words[0], *after, *must, say(time.Now())); err != nil {
		return err
	}
	return watched() // the one from before may just have ended
}

func wake(args []string) error {
	words, err := parse(flag.NewFlagSet("wake", flag.ExitOnError), args, 1, 1, "NAME")
	if err != nil {
		return err
	}
	onlyWhole()
	return mover.Wake(context.Background(), words[0], say(time.Now()))
}

func open(args []string) error {
	flags, asJSON := command("open")
	from := flags.String("from", "", "who may come: addresses or blocks such as 203.0.113.0/24, with commas between them, or everybody")
	port := flags.Int("port", 0, "the number that it gets outside (default: any that is free)")
	pool := flags.String("range", "", "the range of public ports to take it from (default: the first)")
	shut := flags.Bool("close", false, "take the addresses of these ports away again (default: of all)")
	words, err := parse(flags, args, 1, 100, "NAME [PORT...] --from ADDRESS")
	if err != nil {
		return err
	}
	o := mover.Opening{Port: *port, Range: *pool}
	for _, w := range words[1:] {
		if w == "" {
			continue
		}
		n, err := strconv.ParseUint(w, 10, 16)
		if err != nil || n == 0 {
			return fmt.Errorf("%s is not a port", w)
		}
		o.Ports = append(o.Ports, int(n))
	}
	if *shut {
		return mover.Shut(context.Background(), words[0], o.Ports, say(time.Now()))
	}
	switch *from {
	case "":
		return errors.New("say who may come, such as --from 203.0.113.7, or --from everybody")
	case "everybody":
	default:
		o.From = strings.Split(*from, ",")
	}
	at, err := mover.Open(context.Background(), words[0], o, say(time.Now()))
	if *asJSON {
		print(at)
	}
	return err
}

func leave(args []string) error {
	flags := flag.NewFlagSet("leave", flag.ExitOnError)
	sure := flags.Bool("yes", false, "even though somebody still comes by way of this host, or nobody could reach it then")
	quiet := flags.Duration("quiet-for", 5*time.Minute, "for how long nobody may have come by way of this host, 24h at most")
	words, err := parse(flags, args, 1, 1, "NAME")
	if err != nil {
		return err
	}
	onlyWhole()
	return mover.Leave(context.Background(), words[0], *sure, *quiet, say(time.Now()))
}

func free(args []string) error {
	words, err := parse(flag.NewFlagSet("free", flag.ExitOnError), args, 1, 1, "NAME")
	if err != nil {
		return err
	}
	onlyWhole()
	return mover.Free(context.Background(), words[0], say(time.Now()))
}

func forget(args []string) error {
	flags := flag.NewFlagSet("forget", flag.ExitOnError)
	sure := flags.Bool("yes", false, "even though its clients lose it")
	words, err := parse(flags, args, 1, 1, "NAME")
	if err != nil {
		return err
	}
	onlyWhole()
	return mover.Forget(context.Background(), words[0], *sure)
}

func status([]string) error {
	all, err := mover.Look(context.Background())
	if err == nil {
		print(all)
	}
	return err
}

func print(v any) {
	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	out.Encode(v)
}

// recovers ends what was cut off. Which way, the gate, the journal or the machine says, and only if it cannot end so, the one who calls it.
func recovers(args []string) error {
	flags := flag.NewFlagSet("recover", flag.ExitOnError)
	original := flags.Bool("original", false, "the machine of NAME will never run again, so the move of NAME cannot end as others do. The original goes on, with what it had when it was stopped")
	sure := flags.Bool("yes", false, "with --original: also if virtax cannot say whether that machine runs")
	words, err := parse(flags, args, 0, 1, "[NAME --original [--yes]]")
	if err != nil {
		return err
	}
	if *original != (words[0] != "") || *sure && !*original {
		return errors.New("usage: transplant recover, or transplant recover NAME --original [--yes]")
	}
	if *original {
		return mover.Original(context.Background(), words[0], *sure, say(time.Now()))
	}
	return recoverAll()
}

func recoverAll() error {
	var errs []error
	for _, dir := range mover.Journals() {
		errs = append(errs, mover.Recover(context.Background(), dir, say(time.Now())))
	}
	return errors.Join(append(errs, mover.Tidy(context.Background(), say(time.Now())))...)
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
	memory := machineFlags(flags, &o)
	flags.BoolVar(&o.NoPrecopy, "no-precopy", false, "copy the memory only while the container stands still")
	asJSON := flags.Bool("json", false, "print the measurements as JSON")
	words, err := parse(flags, args, 1, 1, "CONTAINER")
	if err != nil {
		return err
	}
	o.Container = words[0]
	if *memory != "" {
		n, err := bytes(*memory)
		if err != nil {
			return fmt.Errorf("-memory: %w", err)
		}
		o.Memory = n
	}
	return worked(&o, func(ctx context.Context) error {
		r, err := mover.Move(ctx, o)
		if r != nil && *asJSON {
			print(r)
		}
		return err
	})
}

// worked does something that includes a move, in a second process that is guarded by this one.
func worked(o *mover.Options, do func(context.Context) error) error {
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
	return do(ctx)
}

// guard lets a second process do the move, and ends it well if that one is killed, or fails and cannot clean up itself. If
// both are killed at once, transplant recover does the same later.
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
	since := mover.Started(cmd.Process.Pid)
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
	tell := say(time.Now())
	if !ended.Exited() {
		tell("the mover was killed: %v", ended)
	}
	if !ended.Exited() && mover.Moved(cmd.Process.Pid, since) {
		tell("the move had ended well before that")
		os.Exit(3)
	}
	if !mover.Unfinished(cmd.Process.Pid) {
		os.Exit(1) // it has said why, and has cleaned up, or it had not begun
	}
	signal.Stop(signals) // from here on, Ctrl-C leaves the rest to transplant recover
	for began, wait := time.Now(), time.Second; ; wait = min(2*wait, 30*time.Second) {
		err := mover.RecoverOf(context.Background(), cmd.Process.Pid, tell)
		if err == nil {
			break
		} else if time.Since(began) > 10*time.Minute {
			return fmt.Errorf("%w. Run: transplant recover", err)
		}
		tell("this did not end yet, and is tried again in %v: %v", wait, err)
		time.Sleep(wait)
	}
	os.Exit(3)
	return nil
}
