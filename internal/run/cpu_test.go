package run

import (
	"slices"
	"testing"
)

func TestLacks(t *testing.T) {
	old := can("processor\t: 0\nflags\t\t: fpu sse sse2 vmx avx avx512f hypervisor\n\nprocessor\t: 1\nflags\t\t: fpu\n")
	if want := []string{"sse", "sse2", "avx", "avx512f"}; !slices.Equal(old, want) {
		t.Fatalf("found %v", old)
	}
	if got := Lacks(old, can("flags : avx sse2 sse\n")); !slices.Equal(got, []string{"avx512f"}) {
		t.Fatalf("lacks %v", got)
	}
}
