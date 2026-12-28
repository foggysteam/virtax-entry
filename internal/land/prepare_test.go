package land

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// What the runtime reads of a container's limits, before the move and in the machine.
func TestLimits(t *testing.T) {
	here := unix.Mkdev(254, 0)
	for _, x := range []struct{ was, is string }{
		{`{"memory":{"limit":9223372036854771712},"cpu":{"shares":512,"quota":150000}}`, `{"cpu":{"quota":150000,"shares":512},"memory":{"limit":9223372036854771712}}`},
		{`{"blockIO":{"weight":300,"throttleReadIOPSDevice":[{"major":8,"minor":0,"rate":400}]}}`, `{"blockIO":{"throttleReadIOPSDevice":[{"major":254,"minor":0,"rate":400}],"weight":300}}`},
		{`{"blockIO":{"throttleWriteBpsDevice":[{"major":8,"minor":0,"rate":20971520},{"major":259,"minor":3,"rate":18446744073709551615},{"major":8,"minor":16,"rate":1048576}],"throttleReadBpsDevice":[]}}`,
			`{"blockIO":{"throttleWriteBpsDevice":[{"major":254,"minor":0,"rate":1048576}]}}`},
		{`{"cpu":{"cpus":"0-1","mems":"0"}}`, `{"cpu":{"cpus":"0-1"}}`}, // both are here
		{`{"cpu":{"cpus":"64,66-67"}}`, `{"cpu":{"cpus":"0-2"}}`},
		{`{"cpu":{"cpus":"4-7"}}`, `{"cpu":{}}`}, // as many as there are
		{`{"cpu":{"cpus":"nonsense"}}`, `{"cpu":{"cpus":"nonsense"}}`},
	} {
		var r map[string]any
		d := json.NewDecoder(bytes.NewReader([]byte(x.was)))
		d.UseNumber()
		if err := d.Decode(&r); err != nil {
			t.Fatal(err)
		}
		limits(r, here, 4)
		if is, err := json.Marshal(r); err != nil || string(is) != x.is {
			t.Errorf("%s\nbecame %s\n and not %s %v", x.was, is, x.is, err)
		}
	}
}

// Only a whole disk can have a limit, and most have parts.
func TestDisk(t *testing.T) {
	n, err := disk("/")
	if err != nil {
		t.Fatal(err)
	}
	if unix.Major(n) == 0 {
		t.Skip("what is here is on no disk of its own")
	}
	if _, err := os.Stat(fmt.Sprintf("/sys/dev/block/%d:%d/queue", unix.Major(n), unix.Minor(n))); err != nil {
		t.Error("not a whole disk:", err)
	}
}
