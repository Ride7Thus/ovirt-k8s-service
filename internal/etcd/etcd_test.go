package etcd

import (
	"crypto/sha256"
	"slices"
	"testing"
)

func TestChecksum(t *testing.T) {
	t.Parallel()
	data := []byte("the data of a cluster, longer than a checksum is")
	sum := sha256.Sum256(data)
	whole := slices.Concat(data, sum[:])
	for _, size := range []int{1, 7, 32, 33, len(whole)} {
		for cut, want := range map[int]bool{0: true, 1: false, 32: false, len(whole): false} {
			c := &checksum{hash: sha256.New()}
			for part := range slices.Chunk(whole[:len(whole)-cut], size) {
				c.add(part)
			}
			if c.ok() != want {
				t.Errorf("parts of %d, %d less: %t", size, cut, c.ok())
			}
		}
	}
}
