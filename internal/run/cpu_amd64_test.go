package run

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// The kernel reads the same bits. What it lists under a name of the table, the table has to find. That checks the table.
func TestCPU(t *testing.T) {
	raw, _ := os.ReadFile("/proc/cpuinfo")
	_, flags, _ := strings.Cut(string(raw), "\nflags")
	flags, _, _ = strings.Cut(flags, "\n")
	listed, found, checked := strings.Fields(flags), CPU(), 0
	for _, word := range strings.Fields(usable) {
		if _, name, ok := strings.Cut(word, ":"); ok && slices.Contains(listed, name) {
			checked++
			if !slices.Contains(found, name) {
				t.Errorf("the kernel lists %s, and it was not found", name)
			}
		}
	}
	if checked < 10 {
		t.Errorf("only %d names could be checked", checked)
	}
	for _, name := range found {
		if !slices.Contains(listed, name) {
			t.Logf("found, and not listed by the kernel: %s", name)
		}
	}
}

func TestLacks(t *testing.T) {
	if got := Lacks([]string{"sse3", "avx512f", "avx"}, []string{"avx", "sse3"}); !slices.Equal(got, []string{"avx512f"}) {
		t.Fatalf("lacks %v", got)
	}
}
