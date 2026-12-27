package mover

import (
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
