package land

import (
	"bufio"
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
