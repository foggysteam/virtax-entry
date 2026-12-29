package mover

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Two workers share 72 GiB. virtax has handed 64 of them to one, and 8 to the other, and lets the writes of each wait by its own share.
func TestPool(t *testing.T) {
	read := func(raw string) (p pool) {
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// As vx cluster pool --json says it: "two" has 7 GiB of its 8 in use.
	p := read(`{"volumes": [{"volume": "shared", "size": 77309411328, "used": 11811160064, "handed": 77309411328, "by": [
		{"node": "one", "handed": 68719476736, "used": 4294967296}, {"node": "two", "handed": 8589934592, "used": 7516192768}]}], "reserve": 19327352832}`)
	for _, c := range []struct {
		worker     string
		free, kept uint64
	}{{"one", 60 * gib, 16 * gib}, {"two", gib, 2 * gib}} {
		if l := p.at(c.worker); !l.known || l.free != c.free || l.kept != c.kept {
			t.Errorf("%s: %+v", c.worker, l)
		}
	}
	if l := p.best(); l.worker != "one" {
		t.Errorf("the one with the most room: %+v", l)
	}
	if err := p.at("two").takes(1, "this"); err == nil || !strings.Contains(err.Error(), "1.0 GiB are free for the machines on two, this may take 0.0 GiB, and once no more than 2.0 GiB") {
		t.Error("what others have left is of no use to it:", err)
	}
	if p.at("two").lasts(0) == nil {
		t.Error("a move would go on there")
	}
	if err := errors.Join(p.at("one").takes(43*gib, "this"), p.at("one").lasts(20*gib)); err != nil {
		t.Error(err)
	}
	if p.at("one").takes(44*gib, "this") == nil {
		t.Error("exactly what is kept is too little")
	}

	// What nobody was handed yet is there for all. With one worker that is the whole pool, and virtax says itself what it keeps.
	p = read(`{"volumes": [{"volume": "a", "size": 107374182400, "used": 1073741824, "handed": 68719476736, "by": [{"node": "one", "handed": 68719476736, "used": 1073741824}]}], "reserve": 26843545600}`)
	if l := p.at("one"); l.free != 99*gib || l.kept != 25*gib {
		t.Errorf("%+v", l)
	}
	if l := p.at("new"); l.free != 36*gib || l.kept != 9*gib {
		t.Errorf("one that was handed nothing: %+v", l)
	}
	// 100 GiB in all, 5 in use, and nobody says by whom.
	if l := read(`{"volumes": [{"size": 107374182400, "used": 5368709120}]}`).at("one"); l.free != 95*gib || l.kept != 25*gib {
		t.Errorf("%+v", l)
	}

	// All of it is handed out, and this one has nothing. That is no room, and not a virtax that says nothing.
	p = read(`{"volumes": [{"size": 68719476736, "used": 0, "handed": 68719476736, "by": [{"node": "one", "handed": 68719476736, "used": 0}]}]}`)
	if p.at("two").takes(1, "this") == nil {
		t.Error("a worker without any storage takes more")
	}
	p = read(`{"volumes": [{"size": 68719476736, "used": 77309411328, "handed": 68719476736, "by": [{"node": "one", "handed": 68719476736, "used": 77309411328}]}]}`)
	if p.at("one").takes(1, "this") == nil { // it may count what it is about to give back
		t.Error("a pool with nothing free takes more")
	}
	if err := errors.Join((pool{}).at("one").takes(gib, "this"), (pool{}).best().lasts(gib)); err != nil {
		t.Error("a virtax that says nothing stops somebody:", err)
	}
}

// virtax did not answer for a minute, and 18 GiB went meanwhile. In the next second it will not be as much.
func TestUntil(t *testing.T) {
	if n := until(18*gib, time.Minute, time.Second); n != 18*gib/60 {
		t.Errorf("%.2f GiB", float64(n)/gib)
	}
	if n := until(gib, time.Second, 3*time.Second); n != 3*gib { // it is slow to answer, so the next look comes later
		t.Errorf("%.2f GiB", float64(n)/gib)
	}
	if n := until(gib, time.Millisecond, time.Second); n != gib {
		t.Errorf("%.2f GiB", float64(n)/gib)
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
