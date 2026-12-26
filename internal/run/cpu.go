package run

import (
	"os"
	"slices"
	"strings"
)

// What a program may look for in its processor and then use without asking again. The kernel's list has more, which only
// kernels use, or which a kernel switches on for a program, as shadow stacks: CRIU looks after those.
const usable = `cmov cx8 fxsr mmx mmxext sse sse2 pni ssse3 sse4_1 sse4_2 sse4a misalignsse 3dnow 3dnowext 3dnowprefetch cx16
lahf_lm popcnt abm movbe aes vaes pclmulqdq vpclmulqdq gfni sha_ni sha512 sm3 sm4 rdrand rdseed rdtscp rdpid fsgsbase adx bmi1 bmi2
f16c fma fma4 xop tbm avx avx2 avx_vnni avx_ifma avx_ne_convert avx_vnni_int8 avx_vnni_int16 avx10 avx512f avx512dq avx512cd avx512bw
avx512vl avx512er avx512pf avx512ifma avx512vbmi avx512_vbmi2 avx512_vnni avx512_bitalg avx512_vpopcntdq avx512_vp2intersect
avx512_bf16 avx512_fp16 avx512_4vnniw avx512_4fmaps amx_tile amx_int8 amx_bf16 amx_fp16 amx_complex xsave xsaveopt xsavec xgetbv1
clflushopt clwb clzero cldemote movdiri movdir64b serialize waitpkg enqcmd wbnoinvd hle rtm ospke`

// CPU says what this host's processor can do for programs.
func CPU() []string {
	raw, _ := os.ReadFile("/proc/cpuinfo")
	return can(string(raw))
}

func can(cpuinfo string) (found []string) {
	known := strings.Fields(usable)
	for line := range strings.Lines(cpuinfo) {
		if name, flags, _ := strings.Cut(line, ":"); strings.TrimSpace(name) == "flags" {
			for _, f := range strings.Fields(flags) {
				if slices.Contains(known, f) {
					found = append(found, f)
				}
			}
			break
		}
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
