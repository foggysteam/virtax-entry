package run

import (
	"slices"
	"strconv"
	"strings"
)

// What a program may find in its processor and then use without asking again: the leaf and subleaf of the CPUID instruction,
// the register, and what its bits mean. /proc/cpuinfo would not do. A kernel leaves out there what it does not trust or use,
// and a program that asks the processor itself finds it all the same. Intel's AMX is not among them: a program has to ask the
// kernel for it first, and CRIU does not carry that permission to any other place, whatever the processor there can do.
const usable = `
1 0 c 0:sse3 1:pclmulqdq 9:ssse3 12:fma 13:cx16 19:sse4_1 20:sse4_2 22:movbe 23:popcnt 25:aes 26:xsave 27:osxsave 28:avx 29:f16c 30:rdrand
7 0 b 0:fsgsbase 3:bmi1 4:hle 5:avx2 8:bmi2 11:rtm 16:avx512f 17:avx512dq 18:rdseed 19:adx 21:avx512ifma 23:clflushopt 24:clwb 26:avx512pf 27:avx512er 28:avx512cd 29:sha_ni 30:avx512bw 31:avx512vl
7 0 c 1:avx512vbmi 4:ospke 5:waitpkg 6:avx512_vbmi2 8:gfni 9:vaes 10:vpclmulqdq 11:avx512_vnni 12:avx512_bitalg 14:avx512_vpopcntdq 22:rdpid 25:cldemote 27:movdiri 28:movdir64b 29:enqcmd
7 0 d 2:avx512_4vnniw 3:avx512_4fmaps 8:avx512_vp2intersect 14:serialize 23:avx512_fp16
7 1 a 0:sha512 1:sm3 2:sm4 4:avx_vnni 5:avx512_bf16 23:avx_ifma
7 1 d 4:avx_vnni_int8 5:avx_ne_convert 10:avx_vnni_int16 19:avx10
13 1 a 0:xsaveopt 1:xsavec 2:xgetbv1
2147483649 0 c 0:lahf_lm 5:abm 6:sse4a 7:misalignsse 8:3dnowprefetch 11:xop 16:fma4 21:tbm
2147483649 0 d 22:mmxext 27:rdtscp 30:3dnowext 31:3dnow
2147483656 0 b 0:clzero`

// Which registers the kernel saves for programs, by the bits of XCR0. Without that they cannot use them.
const saved = "2:avx-registers 5:avx512-registers"

func cpuid(leaf, subleaf uint32) (a, b, c, d uint32)
func xgetbv() (a, d uint32)

// CPU says what this host's processor can do for programs.
func CPU() (found []string) {
	add := func(value uint32, bits []string) {
		for _, bit := range bits {
			n, name, _ := strings.Cut(bit, ":")
			if i, _ := strconv.Atoi(n); value>>i&1 == 1 {
				found = append(found, name)
			}
		}
	}
	for line := range strings.Lines(strings.TrimSpace(usable)) {
		f := strings.Fields(line)
		leaf, _ := strconv.ParseUint(f[0], 10, 32)
		subleaf, _ := strconv.Atoi(f[1])
		if last, _, _, _ := cpuid(uint32(leaf)&(1<<31), 0); uint32(leaf) > last {
			continue
		}
		a, b, c, d := cpuid(uint32(leaf), uint32(subleaf))
		add(map[string]uint32{"a": a, "b": b, "c": c, "d": d}[f[2]], f[3:])
	}
	if slices.Contains(found, "osxsave") {
		a, _ := xgetbv()
		add(a, strings.Fields(saved))
	}
	return found
}

// Lacks says what is in want and not in has.
func Lacks(want, has []string) (missing []string) {
	for _, w := range want {
		if !slices.Contains(has, w) {
			missing = append(missing, w)
		}
	}
	return missing
}
