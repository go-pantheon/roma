package ownership

import (
	"errors"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestIncompleteCommittedMetadata(t *testing.T) {
	t.Parallel()
	for _, omit := range []string{"commit", "digest", "change", "boot", "activation"} {
		meta := bson.M{"epoch": int64(3), "boot": "old", "activation": "old-key", "change": "old-key", "commit": "ack", "digest": strings.Repeat("c", 64)}
		delete(meta, omit)
		raw, err := bson.Marshal(bson.M{"id": int64(1), "version": int64(3), "ownership": meta})
		if err != nil {
			t.Fatal(err)
		}
		writes := 0
		s := fixture(script{load: func(int64) (bson.Raw, error) { return raw, nil }, apply: func(*operation) (bson.Raw, error) { writes++; return nil, errInvalid }})
		if _, _, err := s.Acquire(t.Context(), 1, nil); !errors.Is(err, errInvalid) || writes != 0 {
			t.Fatalf("missing %s reached takeover (writes=%d, error=%v)", omit, writes, err)
		}
	}
}

func TestCommittedSeedHasReceipt(t *testing.T) {
	t.Parallel()
	op := operation{id: 17, after: Token{1, "A", "a"}, receipt: "a"}
	if err := op.insert("id", bson.M{"version": int64(1), "state": "new"}); err != nil {
		t.Fatal(err)
	}
	if !ValidSavedSnapshot(op.data, "id", 17) {
		t.Fatal("committed seed cannot be read")
	}
}
