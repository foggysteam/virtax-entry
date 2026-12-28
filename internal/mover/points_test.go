package mover

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPool(t *testing.T) {
	const gib = 1 << 30
	var p pool // as vx cluster pool --json says it
	if err := json.Unmarshal([]byte(`{"volumes": [{"volume": "a", "size": 8589934592, "used": 4294967296, "by": []}, {"volume": "b", "size": 4294967296, "used": 1073741824}], "reserve": 3221225472}`), &p); err != nil {
		t.Fatal(err)
	}
	if err := p.takes(3 * gib); err != nil { // 7 are free, and 4 would be left
		t.Error(err)
	}
	if err := p.takes(4 * gib); err == nil || !strings.Contains(err.Error(), "7.0 GiB are free, the memory of this machine may take 4.0 GiB, and once no more than 3.0 GiB") {
		t.Error("exactly what is kept is too little:", err)
	}
	p.Volumes[0].Used = 9 * gib // it may count what it is about to give back
	if p.takes(1) == nil {
		t.Error("a pool with nothing free takes more")
	}
	if err := (pool{}).takes(gib); err != nil {
		t.Error("a virtax that says nothing stops somebody:", err)
	}
}
