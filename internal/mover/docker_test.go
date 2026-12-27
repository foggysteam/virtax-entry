package mover

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A removal that is under way already is waited for. Any other refusal is one.
func TestDiscard(t *testing.T) {
	asked, says := 0, "removal of container x is already in progress"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked++; asked > 3 {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message": "No such container: x"}`)
			return
		}
		w.WriteHeader(http.StatusConflict)
		fmt.Fprintf(w, `{"message": %q}`, says)
	}))
	defer s.Close()
	was := docker
	defer func() { docker = was }()
	docker = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", s.Listener.Addr().String())
	}}}
	if err := discard(t.Context(), "x"); err != nil || asked != 4 {
		t.Errorf("asked %d times, and then: %v", asked, err)
	}
	asked, says = 0, "it may not be removed"
	if err := discard(t.Context(), "x"); err == nil || asked != 1 {
		t.Errorf("a refusal was asked for %d times: %v", asked, err)
	}
}
