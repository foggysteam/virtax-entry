package land

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"transplant/internal/run"
	"transplant/internal/wire"
)

// Somebody comes to a fork before it has noticed that it is one. That connection has to last.
func TestFirstClientOfAFork(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	own := ownAddress()
	if own == "" {
		t.Skip("needs an address")
	}
	defer func(was string) { base = was }(base)
	base = t.TempDir()
	if _, err := run.In(t.Context(), "netns add "+netns+"\n", "ip", "-batch", "-"); err != nil {
		t.Fatal(err)
	}
	defer run.Out(t.Context(), "ip", "netns", "del", netns)
	if _, err := run.Out(t.Context(), "ip", "-n", netns, "link", "set", "lo", "up"); err != nil {
		t.Fatal(err)
	}
	var program net.Listener
	if err := inside(func() (err error) { program, err = net.Listen("tcp4", "127.0.0.1:0"); return err }); err != nil {
		t.Fatal(err)
	}
	defer program.Close()
	go everyone(program, func(c net.Conn) { go io.Copy(c, c) })
	port := program.Addr().(*net.TCPAddr).Port

	a := &agent{ports: map[int]net.Listener{}, state: &state{Released: true, Left: true, Prepare: wire.Prepare{Machine: "192.0.2.9", Ports: []int{port},
		Nets: []wire.Net{{Name: "eth0", Address: "127.0.0.1/8"}}}}}
	if err := a.openPorts(); err != nil {
		t.Fatal(err)
	}
	defer a.shutPorts()
	client, err := net.Dial("tcp4", net.JoinHostPort(own, strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(10 * time.Second))
	answers := bufio.NewReader(client)
	for _, when := range []string{"first", "after it looked around"} {
		if _, err := client.Write([]byte(when + "\n")); err != nil {
			t.Fatal(when, err)
		}
		if got, err := answers.ReadString('\n'); err != nil || got != when+"\n" {
			t.Fatalf("%s: %q %v", when, got, err)
		}
		a.mu.Lock()
		a.lookAround()
		if !a.state.Fork || a.state.Machine != own {
			t.Error("it does not know that it is a fork")
		}
		a.mu.Unlock()
	}

	// Copies whose disk takes its time: where the state is written stands a pipe that nobody reads from yet. Their first clients come
	// before they notice, meanwhile and after.
	for round := range 20 {
		a.mu.Lock()
		a.state.Machine = "192.0.2.9"
		a.openPorts()
		a.mu.Unlock()
		if err := unix.Mkfifo(at("state.json.new"), 0o600); err != nil {
			t.Fatal(err)
		}
		saved := make(chan struct{})
		go func() {
			defer close(saved)
			for { // as watch does
				a.look()
				a.mu.Lock()
				done := a.state.Machine == own && !a.unsaved
				a.mu.Unlock()
				if done {
					return
				}
			}
		}()
		time.Sleep(time.Duration(round) * 50 * time.Microsecond)
		if err := asked(net.JoinHostPort(own, strconv.Itoa(port))); err != nil {
			t.Errorf("round %d, while its disk is busy: %v", round, err)
		}
		select {
		case <-saved:
			t.Errorf("round %d: it did not wait for its disk", round)
		default:
		}
		disk, err := os.Open(at("state.json.new"))
		if err != nil {
			t.Fatal(err)
		}
		<-saved
		disk.Close()
		os.Remove(at("state.json.new"))
	}
}

// Clients come while the container is getting a network of its own, because this is a fork, or because it leaves the old host. Each of
// them has to wait for it, and none may be turned away, also when one of the commands that make it fails. This changes settings of the
// kernel, so it runs in a network of its own.
func TestClientsWhileTheNetworkIsMade(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	const host, own, before = "forktest", "192.0.2.10", "192.0.2.9"
	if os.Getenv("FORKTEST") == "" {
		script := fmt.Sprintf("netns add %[1]s\nnetns add %[2]s\nlink add out netns %[1]s type veth peer name far netns %[2]s\nlink add old netns %[1]s type veth peer name eth0 netns %[2]s\n", host, netns)
		defer run.Out(t.Context(), "ip", "netns", "del", host)
		defer run.Out(t.Context(), "ip", "netns", "del", netns)
		if _, err := run.In(t.Context(), script, "ip", "-batch", "-"); err != nil {
			t.Fatal(err)
		}
		for where, what := range map[string]string{
			host:  "addr add " + own + "/24 dev out\nlink set out up\nlink set lo up\n",
			netns: "addr add 10.94.0.2/24 dev eth0\nlink set eth0 up\nlink set far up\nlink set lo up\n",
		} {
			if _, err := run.In(t.Context(), what, "ip", "-n", where, "-batch", "-"); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.CommandContext(t.Context(), "ip", "netns", "exec", host, os.Args[0], "-test.run", "^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), "FORKTEST=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	defer func(was string) { base = was }(base)
	base = t.TempDir()
	var program net.Listener
	if err := inside(func() (err error) { program, err = net.Listen("tcp4", ":0"); return err }); err != nil {
		t.Fatal(err)
	}
	defer program.Close()
	go everyone(program, func(c net.Conn) { go io.Copy(c, c) })
	port := program.Addr().(*net.TCPAddr).Port

	spoil := spoiler(t, "ip", "nft")
	a := &agent{ports: map[int]net.Listener{}}
	defer a.shutPorts()
	for round := range 80 {
		when, leaves := time.Duration(round/2)*time.Millisecond/2, round%2 == 1
		if round%8 > 5 {
			spoil(1 + round/8%3)
		}
		a.mu.Lock()
		machine := before
		if leaves {
			machine = own
		}
		a.state = &state{Released: true, Prepare: wire.Prepare{Machine: machine, Ports: []int{port},
			Nets: []wire.Net{{Name: "eth0", MAC: "02:00:00:00:00:02", Address: "10.94.0.2/24", Gateway: "10.94.0.1", GatewayMAC: "02:00:00:00:00:01", MTU: 1400}}}}
		if err := a.openPorts(); err != nil {
			t.Fatal(err)
		}
		a.mu.Unlock()
		over := make(chan struct{})
		go func() {
			defer close(over)
			a.mu.Lock()
			defer a.mu.Unlock()
			if !leaves {
				a.lookAround()
			} else if err := a.forkNetwork(t.Context()); err != nil {
				t.Error(err)
			}
		}()
		time.Sleep(when)
		if err := asked(net.JoinHostPort(own, strconv.Itoa(port))); err != nil {
			t.Errorf("%v after it began, leaves %v: %v", when, leaves, err)
		}
		<-over
		if !leaves && (!a.state.Fork || *a.self.Load() != own) {
			t.Fatal("it does not know that it is a fork")
		}
	}

	// The container's side does not answer for some seconds, as in a machine whose memory is still on its way. The client waits. And if the
	// network is made anew while he waits, that does not wait for him.
	in := func(script string) {
		if _, err := run.In(t.Context(), script, "ip", "netns", "exec", netns, "nft", "-f", "-"); err != nil {
			t.Fatal(err)
		}
	}
	for _, anew := range []bool{false, true} {
		in(fmt.Sprintf("table ip slow { chain in { type filter hook input priority 0; tcp dport %d tcp flags syn drop; }; }\n", port))
		answer, began := make(chan error, 1), time.Now()
		go func() { answer <- asked(net.JoinHostPort(own, strconv.Itoa(port))) }()
		time.Sleep(200 * time.Millisecond)
		if anew {
			if err := a.forkNetwork(t.Context()); err != nil {
				t.Error(err)
			}
			if took := time.Since(began); took > 2*time.Second {
				t.Errorf("its network waited %v for a client", took)
			}
		}
		time.Sleep(4 * time.Second)
		in("delete table ip slow\n")
		if err := <-answer; err != nil {
			t.Errorf("a program that is slow, and its network made anew is %v: %v after %v", anew, err, time.Since(began))
		}
	}
}

// One port of the program takes nobody, and more wait for it than may. Clients of another port do not notice, and those get to know in time.
func TestPortThatTakesNobody(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	if os.Getenv("FORKTEST") == "" {
		const host = "forktest"
		for _, ns := range []string{host, netns} {
			defer run.Out(t.Context(), "ip", "netns", "del", ns)
			if _, err := run.In(t.Context(), "netns add "+ns+"\n", "ip", "-batch", "-"); err != nil {
				t.Fatal(err)
			}
			if _, err := run.Out(t.Context(), "ip", "-n", ns, "link", "set", "lo", "up"); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.CommandContext(t.Context(), "ip", "netns", "exec", host, os.Args[0], "-test.run", "^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), "FORKTEST=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	var good net.Listener
	var full int
	if err := inside(func() (err error) {
		if good, err = net.Listen("tcp4", "127.0.0.1:0"); err != nil {
			return err
		}
		// Who comes to this one is not even refused.
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
		if err == nil {
			err = errors.Join(unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}), unix.Listen(fd, 0))
		}
		if err == nil {
			var at unix.Sockaddr
			at, err = unix.Getsockname(fd)
			full = at.(*unix.SockaddrInet4).Port
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	go everyone(good, func(c net.Conn) { go io.Copy(c, c) })
	port := good.Addr().(*net.TCPAddr).Port
	defer func(was time.Duration) { patience = was }(patience)
	patience = 4 * time.Second
	a := &agent{ports: map[int]net.Listener{}, state: &state{Released: true}}
	defer a.shutPorts()
	if err := errors.Join(a.listen("127.0.0.1", port, "127.0.0.1"), a.listen("127.0.0.1", full, "127.0.0.1")); err != nil {
		t.Fatal(err)
	}
	began, last := time.Now(), make(chan time.Duration, 600)
	for range cap(last) {
		c, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", full))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		go func() {
			c.SetReadDeadline(began.Add(4 * patience))
			c.Read(make([]byte, 1))
			last <- time.Since(began)
		}()
	}
	time.Sleep(500 * time.Millisecond)
	soon := time.Now()
	if err := asked(fmt.Sprintf("127.0.0.1:%d", port)); err != nil || time.Since(soon) > time.Second {
		t.Errorf("the other port answered after %v: %v", time.Since(soon), err)
	}
	longest := time.Duration(0)
	for range cap(last) - 2 { // the kernel itself takes one or two for it
		longest = max(longest, <-last)
	}
	if longest > patience*3/2 {
		t.Errorf("somebody waited %v for a program that takes nobody", longest)
	}
}

// Somebody on the machine's network knows the container's address, and sends what is for it to the machine. That must not lead to a port
// that was never published. The way out, and the way to a published one, stay open.
func TestNobodyComesInToAFork(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	const host, stranger, own, theirs = "forktest", "forkstranger", "192.0.2.10", "192.0.2.11"
	if at := os.Getenv("FORKTEST_ASK"); at != "" {
		if err := asked(at); err != nil {
			t.Fatal(err)
		}
		return
	}
	if os.Getenv("FORKTEST") == "" {
		script := fmt.Sprintf("netns add %[1]s\nnetns add %[2]s\nnetns add %[3]s\nlink add out netns %[1]s type veth peer name eth0 netns %[3]s\n", host, netns, stranger)
		for _, ns := range []string{host, netns, stranger} {
			defer run.Out(t.Context(), "ip", "netns", "del", ns)
		}
		if _, err := run.In(t.Context(), script, "ip", "-batch", "-"); err != nil {
			t.Fatal(err)
		}
		for where, what := range map[string]string{
			host:     "addr add " + own + "/24 dev out\nlink set out up\nlink set lo up\n",
			stranger: "addr add " + theirs + "/24 dev eth0\nlink set eth0 up\nlink set lo up\nroute add 10.94.0.0/24 via " + own + "\n",
			netns:    "link set lo up\n",
		} {
			if _, err := run.In(t.Context(), what, "ip", "-n", where, "-batch", "-"); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.CommandContext(t.Context(), "ip", "netns", "exec", host, os.Args[0], "-test.run", "^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), "FORKTEST=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	var public, private net.Listener
	if err := inside(func() (err error) {
		public, err = net.Listen("tcp4", ":0")
		if err == nil {
			private, err = net.Listen("tcp4", ":0")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	echo := func(c net.Conn) { go io.Copy(c, c) }
	go everyone(public, echo)
	go everyone(private, echo)
	port := func(l net.Listener) int { return l.Addr().(*net.TCPAddr).Port }
	a := &agent{ports: map[int]net.Listener{}, state: &state{Released: true, Fork: true, Prepare: wire.Prepare{Machine: own, Ports: []int{port(public)}, Private: []int{port(private)},
		Nets: []wire.Net{{Name: "eth0", MAC: "02:00:00:00:00:02", Address: "10.94.0.2/24", Gateway: "10.94.0.1", GatewayMAC: "02:00:00:00:00:01", MTU: 1400, Routes: []wire.Route{{To: "default", Via: "10.94.0.1"}}}}}}}
	defer a.shutPorts()
	if err := a.ownNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := a.openPorts(); err != nil {
		t.Fatal(err)
	}
	ask := func(ip string, l net.Listener) error {
		cmd := exec.CommandContext(t.Context(), "timeout", "3", "ip", "netns", "exec", stranger, os.Args[0], "-test.run", "^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), "FORKTEST_ASK="+net.JoinHostPort(ip, strconv.Itoa(port(l))))
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	if err := ask(own, public); err != nil {
		t.Error("the published port:", err)
	}
	if ask(own, private) == nil {
		t.Error("the private port answers at the machine's address")
	}
	if ask("10.94.0.2", private) == nil || ask("10.94.0.2", public) == nil {
		t.Error("somebody comes in at the container's own address")
	}
	if err := inside(func() error {
		_, err := run.Out(t.Context(), "ping", "-c1", "-W2", theirs)
		return err
	}); err != nil {
		t.Error("the way out:", err)
	}
	if _, err := run.Out(t.Context(), "ip", "addr", "flush", "dev", "out"); err != nil {
		t.Fatal(err)
	}
	if at := ownAddress(); at != "" { // for a moment it has none. The gateway of the container's network is there, but that is not its own
		t.Error("it takes this for its address:", at)
	}
}

// spoiler puts something in front of these programs that lets one of the next calls with "-" for input fail, the first, second or third.
func spoiler(t *testing.T, programs ...string) func(which int) {
	dir := t.TempDir()
	for _, name := range programs {
		real, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		script := fmt.Sprintf("#!/bin/sh\nfor last; do :; done\nn=$(cat %[1]s/n 2>/dev/null || echo 0)\n"+
			"if [ \"$last\" = - ] && [ $n -gt 0 ]; then echo $((n - 1)) > %[1]s/n; [ $n != 1 ] || { echo made to fail >&2; exit 1; }; fi\nexec %[2]s \"$@\"\n", dir, real)
		if err := os.WriteFile(dir+"/"+name, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return func(which int) {
		if err := os.WriteFile(dir+"/n", []byte(strconv.Itoa(which)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func asked(at string) error {
	c, err := net.DialTimeout("tcp4", at, 10*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte("anybody?\n")); err != nil {
		return err
	}
	_, err = bufio.NewReader(c).ReadString('\n')
	return err
}
