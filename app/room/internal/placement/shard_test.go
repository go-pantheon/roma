package placement

import (
	"testing"
)

func TestPartition(t *testing.T) {
	t.Parallel()
	for count := int64(1); count <= 16; count++ {
		for id := int64(0); id <= 256; id++ {
			owners := 0
			for i := range count {
				if (Shard{Index: i, Count: count}).Prefers(id) {
					owners++
					if i != id%count {
						t.Fatal(id, i)
					}
				}
			}
			if (id > 0 && owners != 1) || (id == 0 && owners != 0) {
				t.Fatal(id, count, owners)
			}
		}
	}
	for _, pair := range [][2]string{{"2", "2"}, {"-1", "1"}, {"0", "0"}, {"a", "1"}, {"1", "-1"}} {
		if _, err := parse(pair[0], pair[1]); err == nil {
			t.Fatal(pair)
		}
	}
}
