package land

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"

	"transplant/internal/wire"
)

// What a machine knows after its power went, at any moment around the release.
func TestNoteReleased(t *testing.T) {
	defer func(was string) { base = was }(base)
	base = t.TempDir()
	keep := func(s state) {
		raw, err := json.Marshal(s)
		if err := errors.Join(err, os.WriteFile(at("state.json"), raw, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	is := func(when string, want bool) {
		t.Helper()
		if s, err := known(); err != nil || s.Released != want {
			t.Errorf("%s: released is %v, %v", when, s.Released, err)
		}
	}
	keep(state{Prepare: wire.Prepare{Move: "one"}})
	is("before there is a place", false)
	if err := makePlace(); err != nil {
		t.Fatal(err)
	}
	is("before the release", false)
	if err := noteReleased("one"); errors.Is(err, unix.EINVAL) {
		t.Skip("no direct writes here")
	} else if err != nil {
		t.Fatal(err)
	}
	is("after it", true)
	keep(state{Prepare: wire.Prepare{Move: "on"}})
	is("in another move", false)
	keep(state{})
	is("without a move", false)
	keep(state{Released: true})
	is("as the state itself says", true)
	if err := makePlace(); err != nil {
		t.Fatal(err)
	}
	keep(state{Prepare: wire.Prepare{Move: "one"}})
	is("when all was prepared anew", false)
}
