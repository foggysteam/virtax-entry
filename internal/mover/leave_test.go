package mover

import "testing"

// Whoever would lose the container is named as its owner knows it.
func TestWhoStillComes(t *testing.T) {
	c := &container{Names: map[string][]string{"shop": {"172.18.0.3"}, "demo-shop-1": {"172.18.0.3"}, "0a1b2c": {"172.18.0.3"}, "db": {"172.18.0.2"}}}
	if got := c.who(map[string]int{"172.18.0.3": 8, "192.0.2.7": 1}); got != "1 from 192.0.2.7, 8 from demo-shop-1 (172.18.0.3)" {
		t.Fatal(got)
	}
}
