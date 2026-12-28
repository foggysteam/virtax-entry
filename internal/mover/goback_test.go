package mover

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A container is on its way back to a point, and what can go wrong does.
func onItsWayBack(t *testing.T) (*journal, fakeVirtax, *fakeAgent) {
	keepsJournalsIn(t)
	boot := func(id string) thing {
		return thing{ID: id, Name: id, Disks: []struct{ Name, Disk string }{{"boot", "dsk_" + id}}}
	}
	a := newAgent(t)
	v := newVirtax(t, map[string][]thing{
		"point":   {boot("pnt_there"), boot("pnt_safe")},
		"machine": {{ID: "mch_left", Phase: "running", Labels: map[string]string{"transplant": "m"}}},
	})
	for _, name := range []string{"nft", "ip", "conntrack"} {
		os.WriteFile(filepath.Join(v.dir, name), []byte("#!/bin/sh\n"), 0o755)
	}
	j := &journal{Step: "done", Shut: true, Machine: machine{ID: "mch_left", Name: "tried-1", Address: "198.18.0.2", Agent: a.at, Tunnel: "198.18.0.2:4789", Token: a.token, Mark: "m"},
		Back: &back{Point: "pnt_there", Left: "mch_left", Safe: "pnt_safe"}}
	j.Container.ID, j.Container.Name = strings.Repeat("c", 64), "tried"
	if err := os.MkdirAll(j.Container.dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	return j, v, a
}

func (s fakeVirtax) ids(kind string) (ids []string) {
	for _, x := range s.there()[kind] {
		ids = append(ids, x.ID+" "+x.Labels[from])
	}
	return ids
}

func TestBackToAPoint(t *testing.T) {
	j, v, a := onItsWayBack(t)
	if _, err := j.goBack(t.Context(), t.Logf); err != nil {
		t.Fatal(err)
	}
	now := v.there()["machine"]
	if len(now) != 1 || now[0].Labels[from] != "pnt_there" || j.Machine.ID != now[0].ID || j.Back != nil || j.Shut {
		t.Errorf("machines %v, journal %+v", now, j)
	}
	// Who comes straight to the machine is let in last, when it is sure that it goes on.
	if heard := strings.Split(a.heard(), "\n"); !slices.Equal(heard, []string{"settle null", "only []"}) {
		t.Errorf("the machine was asked: %q", heard)
	}
}

// The machine made from the point cannot be used, and cannot be removed either. Whoever tries again must not take it for the one
// that goes on from the moment before.
func TestLeftFromThePoint(t *testing.T) {
	j, v, _ := onItsWayBack(t)
	v.keep(map[string][]thing{"point": v.there()["point"], "machine": v.there()["machine"], "port": {{ID: "prt_1", Protocol: "udp", Port: 7, Labels: map[string]string{"transplant": "m"}}}})
	if err := scrap(t.Context(), "mch_left"); err != nil {
		t.Fatal(err)
	}
	v.breaks("port route", "machine remove")
	if _, err := j.goBack(t.Context(), t.Logf); err == nil || errors.Is(err, errNotBack) || j.Back.Not != "" {
		t.Fatalf("it says that it goes on: %v, %+v", err, j.Back)
	}
	if now := v.ids("machine"); len(now) != 1 || !strings.HasSuffix(now[0], " pnt_there") {
		t.Fatalf("this test shows nothing: %v", now)
	}
	v.breaks("port route") // the machine from the point is no good, and nor would any be. Now it can be removed
	if _, err := j.goBack(t.Context(), t.Logf); err == nil || errors.Is(err, errNotBack) {
		t.Fatalf("it says that it goes on: %v", err)
	}
	if now := v.ids("machine"); len(now) != 0 {
		t.Fatalf("something is left: %v", now)
	}
	v.breaks("transplant-from=pnt_there")
	_, err := j.goBack(t.Context(), t.Logf)
	if now := v.ids("machine"); !errors.Is(err, errNotBack) || len(now) != 1 || !strings.HasSuffix(now[0], " pnt_safe") || j.Back != nil {
		t.Errorf("it does not go on from the moment before: %v, %v, %+v", err, now, j.Back)
	}
}

// Cut off after it had gone on from the moment before was decided and made: that machine it is, and the reason is still known.
func TestCutOffOnTheWayToTheSecond(t *testing.T) {
	j, v, _ := onItsWayBack(t)
	v.keep(map[string][]thing{"point": v.there()["point"], "machine": {{ID: "mch_new", Phase: "running", Labels: map[string]string{"transplant": "m", from: "pnt_safe"}}}})
	j.Back.Not = "it did not start"
	if _, err := j.goBack(t.Context(), t.Logf); !errors.Is(err, errNotBack) || !strings.Contains(err.Error(), "it did not start") || j.Machine.ID != "mch_new" {
		t.Errorf("%v, machine %s", err, j.Machine.ID)
	}
	if strings.Contains(v.asked(), "machine create") {
		t.Error("another one was made:\n" + v.asked())
	}
}

// Cut off after the container was heard again: clients have talked with it since. So nothing is taken back any more.
func TestCutOffAtTheEnd(t *testing.T) {
	j, v, a := onItsWayBack(t)
	j.Back.Settled = true
	if _, err := j.goBack(t.Context(), t.Logf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(a.heard(), "settle") || strings.Contains(v.asked(), "machine") || j.Back != nil {
		t.Errorf("the machine was asked %q, and virtax:\n%s", a.heard(), v.asked())
	}
}

// Cut off between the copy of the disk and the machine: the disk is found by its label.
func TestDiskOfNobody(t *testing.T) {
	j, v, _ := onItsWayBack(t)
	there := v.there()
	there["disk"] = []thing{{ID: "dsk_nobody", Labels: map[string]string{"transplant": "m"}}, {ID: "dsk_other", Labels: map[string]string{"transplant": "another"}}}
	there["machine"] = nil
	v.keep(there)
	if _, err := j.goBack(t.Context(), t.Logf); err != nil {
		t.Fatal(err)
	}
	if left := strings.Join(v.ids("disk"), " "); strings.Contains(left, "dsk_nobody") || !strings.Contains(left, "dsk_other") {
		t.Error("disks:", left)
	}
}

// Somebody was killed while they made a fork. What there is of it goes, but not while its maker lives.
func TestForkOfNobody(t *testing.T) {
	keepsJournalsIn(t)
	v := newVirtax(t, map[string][]thing{"disk": {{ID: "dsk_1", Labels: map[string]string{"transplant-fork": "f"}}}, "machine": {{ID: "mch_1", Labels: map[string]string{"transplant-fork": "g"}}}})
	if err := errors.Join(making("transplant-fork=f"), making("transplant-fork=g")); err != nil {
		t.Fatal(err)
	}
	if err := Tidy(t.Context(), t.Logf); err != nil || len(v.ids("disk")) != 1 {
		t.Error("its maker still lives:", err, v.ids("disk"))
	}
	made("transplant-fork=g") // this one is complete
	if err := note("transplant-fork=f", "999999999 1"); err != nil {
		t.Fatal(err)
	}
	if err := Tidy(t.Context(), t.Logf); err != nil || len(v.ids("disk")) != 0 || len(v.ids("machine")) != 1 {
		t.Error(err, v.ids("disk"), v.ids("machine"))
	}
}
