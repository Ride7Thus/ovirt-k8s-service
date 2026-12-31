package seal_test

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/seal"
)

func open(keys *seal.Keys, sealed []byte, place ...string) ([]byte, error) {
	r, err := keys.Reader(bytes.NewReader(sealed), place...)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestStream(t *testing.T) {
	const piece = 64 << 10
	keys := mustLoad(t, "1 "+key("a"))
	for _, size := range []int{0, 1, piece - 1, piece, piece + 1, 3 * piece, 3*piece + 5} {
		value := bytes.Repeat([]byte("snapshot"), size/8+1)[:size]
		var sealed bytes.Buffer
		w, err := keys.Writer(&sealed, "backup", "id")
		if err != nil {
			t.Fatal(err)
		}
		// in parts of another size than the pieces
		if _, err := io.CopyBuffer(struct{ io.Writer }{w}, struct{ io.Reader }{bytes.NewReader(value)}, make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
		unfinished := bytes.Clone(sealed.Bytes())
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if got, err := open(keys, sealed.Bytes(), "backup", "id"); err != nil || !bytes.Equal(got, value) {
			t.Fatalf("%d bytes: %d, %v", size, len(got), err)
		}
		if strings.Contains(sealed.String(), "snapshot") {
			t.Error("it is in the clear")
		}
		if _, err := open(keys, sealed.Bytes(), "backup", "other"); err == nil {
			t.Errorf("%d bytes open at another place", size)
		}
		if _, err := open(keys, unfinished, "backup", "id"); err == nil {
			t.Errorf("%d bytes open without the end", size)
		}
		const header = 67
		for _, cut := range []int{1, header, header + piece + 16, sealed.Len() - 1} {
			if cut < sealed.Len() {
				if _, err := open(keys, sealed.Bytes()[:cut], "backup", "id"); err == nil {
					t.Errorf("%d bytes open when cut at %d", size, cut)
				}
			}
		}
		damaged := bytes.Clone(sealed.Bytes())
		damaged[len(damaged)-1] ^= 1
		if _, err := open(keys, damaged, "backup", "id"); err == nil {
			t.Errorf("%d bytes open damaged", size)
		}
	}
}
