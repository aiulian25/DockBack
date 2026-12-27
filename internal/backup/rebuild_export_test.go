package backup

import (
	"bytes"
	"testing"
)

func TestPortainerReconstruction(t *testing.T) {
	a := []byte("services:\n  app:\n    image: test\n")
	b := []byte("services:\n  db:\n    image: db\n")
	for _, d := range [][][]byte{nil, {a, a}, {a, []byte("bad: [")}, {b, nil}} {
		if _, err := rebuildFiles(d); err == nil {
			t.Fatal("partial or ambiguous export")
		}
	}
	files, err := rebuildFiles([][]byte{a, b})
	raw := files["reconstructed-compose.yml"]
	if err != nil || !bytes.Contains(raw, []byte("app:")) || !bytes.Contains(raw, []byte("db:")) || files["docker-compose.yml"] != nil {
		t.Fatalf("%s %v", raw, err)
	}
}
