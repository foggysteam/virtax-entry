// memory MIB LOG fills memory with a pattern that says of each word where and when it was written, and goes on reading and
// rewriting it. A word that is not what it should be is damaged memory, whoever did that. For test/damage.py.
package main

import (
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const words = 512 // in a page

func word(page, written, i uint64) uint64 {
	x := page<<32 ^ written<<9 ^ i
	x = (x ^ x>>30) * 0xbf58476d1ce4e5b9
	x = (x ^ x>>27) * 0x94d049bb133111eb
	return x ^ x>>31
}

func main() {
	mib, _ := strconv.Atoi(os.Args[1])
	log, err := os.OpenFile(os.Args[2], os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		panic(err)
	}
	pages := uint64(mib) * 256
	raw, err := syscall.Mmap(-1, 0, mib<<20, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		panic(err)
	}
	memory := unsafe.Slice((*uint64)(unsafe.Pointer(&raw[0])), pages*words)
	times := make([]uint64, pages) // how often each page was written
	write := func(p uint64) {
		for i := range uint64(words) {
			memory[p*words+i] = word(p, times[p], i)
		}
	}
	for p := range pages {
		write(p)
	}
	var passes, bad atomic.Uint64
	check := func(from, to uint64) {
		for round := uint64(0); ; round++ {
			for p := from; p < to; p++ {
				wrong, zero := 0, 0
				for i := range uint64(words) {
					if is := memory[p*words+i]; is != word(p, times[p], i) {
						wrong++
						if is == 0 {
							zero++
						}
					}
				}
				if wrong > 0 {
					if bad.Add(1) < 40 {
						fmt.Fprintf(log, "%s BAD page %d: %d of %d words, %d of them zero\n", time.Now().Format("15:04:05.000"), p, wrong, words, zero)
					}
					write(p)
				}
				if p%4 == round%4 {
					times[p]++
					write(p)
				}
				if p%256 == 0 {
					time.Sleep(200 * time.Microsecond)
				}
			}
			passes.Add(1)
		}
	}
	go check(0, pages/2)
	go check(pages/2, pages)
	for {
		time.Sleep(time.Second)
		fmt.Fprintf(log, "%s passes %d bad %d\n", time.Now().Format("15:04:05.000"), passes.Load(), bad.Load())
	}
}
