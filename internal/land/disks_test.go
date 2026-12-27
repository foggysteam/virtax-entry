package land

import (
	"fmt"
	"testing"
	"time"
)

func TestStuck(t *testing.T) {
	d, began := disks{}, time.Now()
	for i, step := range []struct {
		written, waiting int
		want             time.Duration
	}{{5, 0, 0}, {5, 3, time.Minute}, {5, 3, 2 * time.Minute}, {6, 3, 0}, {6, 2, time.Minute}, {6, 0, 0}, {6, 1, time.Minute}, {9, 1, 0}} {
		now := began.Add(time.Duration(i) * time.Minute)
		if got := d.stuck(fmt.Sprintf(" 254 0 vda 7 0 80 1 %d 0 90 2 %d 3 3\n   7 0 loop0 0 0 0 0 0 0 0 0 0 0 0\n", step.written, step.waiting), now); got != step.want {
			t.Errorf("minute %d: stuck for %v, and not %v", i, got, step.want)
		}
	}
}
