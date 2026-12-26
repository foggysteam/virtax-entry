package land

import (
	"bytes"
	"testing"
)

func query(kind byte, labels ...string) []byte {
	q := []byte{0xab, 0xcd, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, l := range labels {
		q = append(append(q, byte(len(l))), l...)
	}
	return append(q, 0, 0, kind, 0, 1)
}

func TestAnswersForKnownNames(t *testing.T) {
	known := map[string][]string{"db.shop": {"172.18.0.2", "172.18.0.3"}}
	q := query(typeA, "DB", "shop")
	r := answer(known, append(q, 0, 0, 41), "udp4") // more may follow the question
	if r[0] != 0xab || r[1] != 0xcd || r[2] != 0x81 || r[3] != 0x80 || r[7] != 2 || !bytes.Equal(r[12:len(q)], q[12:]) || !bytes.HasSuffix(r, []byte{0, 4, 172, 18, 0, 3}) {
		t.Fatalf("% x", r)
	}
	if r := answer(known, query(typeAAAA, "db", "shop"), "udp4"); r[7] != 0 || r[3] != 0x80 {
		t.Fatalf("% x", r)
	}
}

func TestQuestionsCutOff(t *testing.T) {
	q := query(typeA, "db", "shop")
	for n := range len(q) {
		if name, _, _ := question(q[:n]); name != "" {
			t.Errorf("%d bytes: %q", n, name)
		}
	}
}
