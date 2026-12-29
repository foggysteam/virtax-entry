package mover

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPool(t *testing.T) {
	var p pool // as vx cluster pool --json says it
	if err := json.Unmarshal([]byte(`{"volumes": [{"volume": "a", "size": 8589934592, "used": 4294967296, "by": []}, {"volume": "b", "size": 4294967296, "used": 1073741824}], "reserve": 3221225472}`), &p); err != nil {
		t.Fatal(err)
	}
	if err := p.takes(3*gib, "this"); err != nil { // 7 are free, and 4 would be left
		t.Error(err)
	}
	if err := p.takes(4*gib, "this"); err == nil || !strings.Contains(err.Error(), "7.0 GiB are free, this may take 4.0 GiB, and once no more than 3.0 GiB") {
		t.Error("exactly what is kept is too little:", err)
	}
	if err := p.lasts(gib); err != nil { // 7 are free, 3 are kept, and twice what was lost would leave 2
		t.Error(err)
	}
	if err := p.lasts(2 * gib); err == nil || !strings.Contains(err.Error(), "only 7.0 GiB are free") {
		t.Error("the next look would come too late:", err)
	}
	p.Volumes[0].Used = 9 * gib // it may count what it is about to give back
	if p.takes(1, "this") == nil {
		t.Error("a pool with nothing free takes more")
	}
	if err := errors.Join((pool{}).takes(gib, "this"), (pool{}).lasts(gib)); err != nil {
		t.Error("a virtax that says nothing stops somebody:", err)
	}
}

func TestDiskUsed(t *testing.T) {
	dir := t.TempDir()
	empty := diskUsed(dir)
	if err := os.WriteFile(filepath.Join(dir, "a"), bytes.Repeat([]byte("x"), 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b", "c"} {
		if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "d"), bytes.Repeat([]byte("x"), 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if used := diskUsed(dir) - empty; used < 2<<20 || used > 2<<20+64<<10 {
		t.Errorf("two files of 1 MiB, one of them with three names, take %d bytes", used)
	}
}

// Somebody was killed on the way back before the moment before was kept, and now virtax does not answer. The machine has all
// that there is, so nobody may take it for gone.
func TestNotBackYet(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"vx", "nft", "ip", "conntrack"} { // each fails, and says that it was asked
		os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho \"$(basename \"$0\") $*\" >> \"$(dirname \"$0\")/asked\"\nexit 1\n"), 0o755)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for _, c := range []struct {
		name, safe string
		goes       bool
	}{{"before the moment before was kept", "", false}, {"after that", "pnt_safe", true}} {
		os.Remove(filepath.Join(dir, "asked"))
		j := &journal{Machine: machine{ID: "mch_left", Mark: "m"}, Back: &back{Point: "pnt_there", Left: "mch_left", Safe: c.safe}}
		j.Container.ID = strings.Repeat("c", 64)
		if err := j.goOnBack(t.Context(), func(string, ...any) {}); err == nil {
			t.Error(c.name, "nothing works, and nobody says so")
		}
		asked, _ := os.ReadFile(filepath.Join(dir, "asked"))
		if goes := strings.Contains(string(asked), "vx machine list"); goes != c.goes {
			t.Errorf("%s: it goes on back is %v. It asked:\n%s", c.name, goes, asked)
		}
	}
}
