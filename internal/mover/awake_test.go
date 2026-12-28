package mover

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A vx that knows one machine. It refuses to wake one that is on its way, as the real one does.
const oneMachine = `#!/bin/sh
cd "$(dirname "$0")"
read -r phase wanted left < state
case "$1 $2" in
"machine get") # each look brings what is on its way nearer
	if [ "$phase" != "$wanted" ]; then
		left=$((left - 1)); [ $left -gt 0 ] || phase=$wanted
		echo "$phase $wanted $left" > state
	fi
	echo "{\"phase\": \"$phase\", \"wanted\": \"$wanted\"}";;
"machine wake")
	echo wake >> asked
	[ "$phase $wanted" = "hibernated hibernated" ] || { echo "error: the machine cannot do this in the phase it is in" >&2; exit 4; }
	[ ! -e broken ] || { echo "error: no room" >&2; exit 5; }
	echo "running running 0" > state;;
esac
`

func TestAwake(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "vx"), []byte(oneMachine), 0o755)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for _, c := range []struct{ name, state, end string }{
		{"asleep", "hibernated hibernated 0", "running running"},
		{"about to sleep", "running hibernated 3", "running running"},
		{"on its way already", "hibernated running 3", "running running"},
		{"awake", "running running 0", "running running"},
		{"stopped", "stopped stopped 0", "stopped stopped"},
	} {
		os.WriteFile(filepath.Join(dir, "state"), []byte(c.state+"\n"), 0o644)
		if err := awake(t.Context(), "m", 10*time.Second); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if now, _ := os.ReadFile(filepath.Join(dir, "state")); !strings.HasPrefix(string(now), c.end) {
			t.Errorf("%s: it ended as %s", c.name, now)
		}
	}
	os.WriteFile(filepath.Join(dir, "state"), []byte("hibernated running 99999\n"), 0o644)
	if err := awake(t.Context(), "m", time.Second); err == nil {
		t.Error("it never arrives, and nobody says so")
	}
	os.WriteFile(filepath.Join(dir, "state"), []byte("hibernated hibernated 0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "broken"), nil, 0o644)
	if err := awake(t.Context(), "m", 10*time.Second); err == nil || !strings.Contains(err.Error(), "no room") {
		t.Errorf("it cannot be woken, and the reason is lost: %v", err)
	}
}

// A machine's name is its phase. One that has stopped has no files to read any more.
const aFork = `#!/bin/sh
case "$1 $2" in
"machine get") echo "{\"phase\": \"$4\"}";;
"machine fs") [ "$4" = running ] && cat "$(dirname "$0")/state";;
"machine logs") echo "its last words";;
esac
`

// A fork may be slow, but it is not said to be there before it is of use, and nobody waits for one whose machine has ended.
func TestForkAnswers(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "vx"), []byte(aFork), 0o755)
	says := func(state string) {
		os.WriteFile(filepath.Join(dir, "new"), []byte(state), 0o644)
		os.Rename(filepath.Join(dir, "new"), filepath.Join(dir, "state"))
	}
	says(`{"Fork": false, "Machine": "192.0.2.9"}`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	program, err := net.Listen("tcp4", "127.0.0.1:0") // its kernel takes connections all the time
	if err != nil {
		t.Fatal(err)
	}
	defer program.Close()
	ports := map[string]string{"80": program.Addr().String()}

	ended := make(chan error, 1)
	go func() {
		began := time.Now()
		err := (&Fork{Machine: "stopped", Address: "192.0.2.10", Ports: ports}).answers(t.Context())
		if took := time.Since(began); err == nil || !strings.Contains(err.Error(), "its machine ended") || !strings.Contains(err.Error(), "its last words") || took > 6*time.Second {
			ended <- fmt.Errorf("after %v: %w", took, errors.Join(errors.New("not told at once that it ended"), err))
		}
		close(ended)
	}()
	began := time.Now()
	time.AfterFunc(time.Second, func() { says(`{"Fork": true, "Machine": "192.0.2.9"}`) }) // a fork of a fork that has not noticed yet
	time.AfterFunc(2*time.Second, func() { says(`{"Fork": true, "Machine": "192.0.2.10"}`) })
	if err := (&Fork{Machine: "running", Address: "192.0.2.10", Ports: ports}).answers(t.Context()); err != nil {
		t.Errorf("a slow one: %v", err)
	} else if took := time.Since(began); took < 2*time.Second || took > 4*time.Second {
		t.Errorf("a slow one was said to be there after %v, and it was after 2 s", took)
	}
	if err := <-ended; err != nil {
		t.Errorf("one whose machine ended: %v", err)
	}
}
