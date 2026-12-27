package ckpt

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func bytesField(num int, body []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(num)<<3|2)
	return append(binary.AppendUvarint(out, uint64(len(body))), body...)
}

func number(num int, v uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(num)<<3), v)
}

func save(t *testing.T, dir, name string, entries ...[]byte) {
	t.Helper()
	img := image{head: binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, magicCommon), 7), entries: entries}
	if err := img.write(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

func join(parts ...[]byte) (out []byte) {
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestFitDropsOnlyWhatTheKernelLacks(t *testing.T) {
	dir := t.TempDir()
	save(t, dir, "mountpoints-1.img",
		join(number(1, 5), bytesField(7, []byte("/proc/latency_stats"))),
		join(number(1, 6), bytesField(7, []byte("./proc/keys"))),
		join(number(1, 7), bytesField(7, []byte("./proc/timer_list"))))
	save(t, dir, "inventory.img", join(number(1, 2), number(6, 2), number(9, 300)))
	creds := join(number(1, 33), bytesField(15, []byte("docker-default")), bytesField(16, []byte("x")), number(17, 1))
	save(t, dir, "core-1.img", join(number(1, 1), bytesField(5, join(number(2, 9), bytesField(10, creds))), number(99, 4)))

	did, err := Fit(dir, false, map[string]bool{"/proc/latency_stats": true, "/proc/timer_list": true})
	if err != nil {
		t.Fatal(err)
	}
	if len(did) != 3 {
		t.Fatalf("reported %q", did)
	}
	mounts, _ := read(filepath.Join(dir, "mountpoints-1.img"))
	if len(mounts.entries) != 1 || text(mounts.entries[0], 7) != "./proc/keys" {
		t.Fatalf("kept %q", mounts.entries)
	}
	inventory, _ := read(filepath.Join(dir, "inventory.img"))
	if want := string(join(number(1, 2), number(9, 300))); string(inventory.entries[0]) != want {
		t.Fatalf("inventory is %x", inventory.entries[0])
	}
	core, _ := read(filepath.Join(dir, "core-1.img"))
	want := join(number(1, 1), bytesField(5, join(number(2, 9), bytesField(10, join(number(1, 33), number(17, 1))))), number(99, 4))
	if string(core.entries[0]) != string(want) {
		t.Fatalf("core is %x, want %x", core.entries[0], want)
	}
}

func TestDamagedImagesAreRefused(t *testing.T) {
	dir := t.TempDir()
	for name, raw := range map[string][]byte{
		"cut length":  join(binary.LittleEndian.AppendUint32(nil, magicCommon), []byte{0, 0, 0, 0, 9, 0}),
		"cut content": join(binary.LittleEndian.AppendUint32(nil, magicCommon), []byte{0, 0, 0, 0, 9, 0, 0, 0, 1}),
		"no header":   {1, 2},
	} {
		path := filepath.Join(dir, "x.img")
		os.WriteFile(path, raw, 0o600)
		if _, err := read(path); err == nil {
			t.Errorf("%s: read without an error", name)
		}
	}
	if _, err := fields([]byte{0x3a, 0xff, 0x01, 'a'}); err == nil {
		t.Error("a field longer than its message was accepted")
	}
}

func TestStats(t *testing.T) {
	dir := t.TempDir()
	save(t, dir, "stats-dump", bytesField(1, join(number(1, 1), number(2, 1500), number(7, 40), number(14, 2))))
	d, err := Stats(dir)
	if err != nil || d.Pages != 42 || d.FrozenUS != 1501 {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestWaiting(t *testing.T) {
	dir := t.TempDir()
	socket := func(ino, state, port uint64) []byte {
		at := join(number(11, 0x020011ac), number(12, 0x010011ac)) // 172.17.0.2 and .1
		return join(number(1, 2), bytesField(4, join(number(2, ino), number(3, 2), number(6, state), number(7, 7000), number(8, port), at)))
	}
	save(t, dir, "files.img", socket(0xa1, 1, 1), socket(0xa2, 1, 2), socket(0xa3, 8, 3), socket(0xa4, 1, 4), socket(0xa5, 1, 5), socket(0xa6, 1, 6), join(number(1, 1), bytesField(3, number(1, 9))))
	save(t, dir, "tcp-stream-a1.img", join(number(2, 500), number(13, 480)))
	f, err := os.OpenFile(filepath.Join(dir, "tcp-stream-a1.img"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("this was not read yet")
	f.Close()
	save(t, dir, "tcp-stream-a2.img", join(number(2, 500), number(13, 500)))
	save(t, dir, "tcp-stream-a3.img", join(number(2, 500), number(13, 480))) // the other side has said goodbye
	save(t, dir, "tcp-stream-a5.img", join(number(2, 500), number(13, 499))) // was in a dump before, and heard nothing since
	save(t, dir, "tcp-stream-a6.img", join(number(2, 0), number(13, 1<<32-1)))
	found, err := Waiting(dir)
	if err != nil || len(found) != 1 || found[0].Here.String() != "172.17.0.2:7000" || found[0].There.String() != "172.17.0.1:1" {
		t.Fatal(found, err)
	}
}
