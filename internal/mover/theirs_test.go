package mover

import (
	"slices"
	"strings"
	"testing"
)

// Somebody makes a machine of their own from a point of ours, and keeps a copy of a disk, with vx and without labels. virtax hands ours on.
// Nothing that this program does to what is its own may touch them.
func theirs(t *testing.T, v fakeVirtax, machine, disk string) (all []string) {
	t.Helper()
	ask := func(args ...string) {
		t.Helper()
		if err := v.answer(args); err != nil {
			t.Fatal(err)
		}
	}
	ask("machine", "capture", machine, "--name", "their-point")
	point := v.there()["point"]
	for range 2 {
		ask("machine", "create", "dsk_any", "--point", point[len(point)-1].ID, "--name", "theirs")
	}
	ask("disk", "copy", disk, "--name", "theirs")
	for kind, there := range v.there() {
		for _, x := range there {
			if x.Name == "theirs" || x.Name == "their-point" {
				if x.Labels[itsOwn] == "" {
					t.Fatalf("this shows nothing: the %s has %v", kind, x.Labels)
				}
				all = append(all, x.ID)
			}
		}
	}
	return all
}

func (s fakeVirtax) lost(ids []string) (lost []string) {
	there := s.there()
	for _, id := range ids {
		if !slices.ContainsFunc(slices.Concat(there["machine"], there["disk"], there["point"]), func(x thing) bool { return x.ID == id }) {
			lost = append(lost, id)
		}
	}
	return lost
}

func TestTheirsStayOnAWayBack(t *testing.T) {
	j, v, _ := onItsWayBack(t)
	there := v.there()
	there["disk"] = []thing{{ID: "dsk_left", Labels: map[string]string{"transplant": "m"}}}
	v.keep(there)
	if err := j.signRest(t.Context()); err != nil {
		t.Fatal(err)
	}
	all := theirs(t, v, "mch_left", "dsk_left")
	if _, err := j.goBack(t.Context(), t.Logf); err != nil {
		t.Fatal(err)
	}
	if lost := v.lost(all); len(lost) > 0 {
		t.Errorf("of theirs %v, these are gone: %v", all, lost)
	}
	if slices.Contains(all, j.Machine.ID) {
		t.Error("the container goes on in their machine, and not from the point")
	}
	if v.lost([]string{"mch_left"}) == nil {
		t.Error("the machine that it went on without is still there")
	}
	// The new one is known as well as the one before.
	all = append(all, theirs(t, v, j.Machine.ID, v.madeDisk(t))...)
	j.Back = &back{Point: "pnt_there", Left: j.Machine.ID, Safe: "pnt_safe"}
	if _, err := j.goBack(t.Context(), t.Logf); err != nil {
		t.Fatal(err)
	}
	if lost := v.lost(all); len(lost) > 0 || slices.Contains(all, j.Machine.ID) {
		t.Errorf("on the second way back these are gone: %v. It goes on in %s", lost, j.Machine.ID)
	}
}

// madeDisk is the last disk that this program made.
func (s fakeVirtax) madeDisk(t *testing.T) string {
	id := ""
	for _, d := range s.there()["disk"] {
		if d.Labels[itsOwn] == d.ID {
			id = d.ID
		}
	}
	if id == "" {
		t.Fatal("no disk of ours says that it is ours")
	}
	return id
}

func TestTheirsStayWhenAForkGoes(t *testing.T) {
	keepsJournalsIn(t)
	id := strings.Repeat("c", 64)
	labels := func(own string) map[string]string {
		return map[string]string{"transplant-fork": "f", "transplant-of": id[:12], itsOwn: own}
	}
	v := newVirtax(t, map[string][]thing{"machine": {{ID: "mch_1", Name: "web-fork-1", Labels: labels("mch_1")}}, "disk": {{ID: "dsk_1", Labels: labels("dsk_1")}}})
	all := theirs(t, v, "mch_1", "dsk_1")
	if forks, err := forksOf(t.Context(), id); err != nil || len(forks) != 1 {
		t.Errorf("forks: %v, %v", forks, err)
	}
	if err := remove(t.Context(), "transplant-fork=f"); err != nil {
		t.Fatal(err)
	}
	if lost := v.lost(all); len(lost) > 0 {
		t.Errorf("of theirs %v, these are gone: %v", all, lost)
	}
	if lost := v.lost([]string{"mch_1", "dsk_1"}); len(lost) != 2 {
		t.Errorf("of the fork, only these are gone: %v", lost)
	}
}
