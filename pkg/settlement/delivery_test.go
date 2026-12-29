package settlement

import (
	"math"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func sampleDelivery() Delivery {
	return Delivery{
		Scope:   "cHJvZA/Ymx1ZQ/cGxheWVy",
		Store:   "GooglePlay",
		TransID: "tx-1",
		UID:     42,
		Seq:     1,
		Product: 1,
		Cents:   99,
		Prize:   map[int64]uint64{1: 1000},
	}
}

func sampleProof() DeliveryProof {
	return DeliveryProof{
		Order:        sampleDelivery(),
		Version:      3,
		Epoch:        2,
		BootID:       "boot-1",
		ActivationID: "act-1",
	}
}

func TestDeliveryAndProofValidation(t *testing.T) {
	t.Parallel()

	d := sampleDelivery()
	require.True(t, d.Valid())

	maxOK := sampleDelivery()
	maxOK.Prize = map[int64]uint64{1: math.MaxInt64}
	require.True(t, maxOK.Valid())

	for name, mutate := range map[string]func(*Delivery){
		"empty scope":      func(v *Delivery) { v.Scope = "" },
		"padded scope":     func(v *Delivery) { v.Scope = " scope " },
		"empty store":      func(v *Delivery) { v.Store = "" },
		"padded store":     func(v *Delivery) { v.Store = " GooglePlay" },
		"empty trans_id":   func(v *Delivery) { v.TransID = "" },
		"blank trans_id":   func(v *Delivery) { v.TransID = "   " },
		"zero uid":         func(v *Delivery) { v.UID = 0 },
		"negative uid":     func(v *Delivery) { v.UID = -1 },
		"zero seq":         func(v *Delivery) { v.Seq = 0 },
		"negative seq":     func(v *Delivery) { v.Seq = -2 },
		"zero product":     func(v *Delivery) { v.Product = 0 },
		"zero cents":       func(v *Delivery) { v.Cents = 0 },
		"nil prize":        func(v *Delivery) { v.Prize = nil },
		"empty prize":      func(v *Delivery) { v.Prize = map[int64]uint64{} },
		"zero item id":     func(v *Delivery) { v.Prize = map[int64]uint64{0: 10} },
		"negative item id": func(v *Delivery) { v.Prize = map[int64]uint64{-1: 10} },
		"zero qty":         func(v *Delivery) { v.Prize = map[int64]uint64{1: 0} },
		"overflow bson":    func(v *Delivery) { v.Prize = map[int64]uint64{1: uint64(math.MaxInt64) + 1} },
	} {
		bad := sampleDelivery()
		mutate(&bad)
		require.False(t, bad.Valid(), name)
	}

	p := sampleProof()
	require.True(t, p.Valid())

	for name, mutate := range map[string]func(*DeliveryProof){
		"invalid order":     func(v *DeliveryProof) { v.Order.Seq = 0 },
		"zero version":      func(v *DeliveryProof) { v.Version = 0 },
		"negative version":  func(v *DeliveryProof) { v.Version = -1 },
		"zero epoch":        func(v *DeliveryProof) { v.Epoch = 0 },
		"negative epoch":    func(v *DeliveryProof) { v.Epoch = -1 },
		"empty boot":        func(v *DeliveryProof) { v.BootID = "" },
		"padded boot":       func(v *DeliveryProof) { v.BootID = " boot-1" },
		"empty activation":  func(v *DeliveryProof) { v.ActivationID = "" },
		"padded activation": func(v *DeliveryProof) { v.ActivationID = "act-1 " },
	} {
		bad := sampleProof()
		mutate(&bad)
		require.False(t, bad.Valid(), name)
	}
}

func TestDeliveryScopeAndPrizeCodec(t *testing.T) {
	t.Parallel()

	scope, err := DeliveryScope("prod", "blue", "player_db")
	require.NoError(t, err)
	require.Equal(t, "cHJvZA/Ymx1ZQ/cGxheWVyX2Ri", scope)

	for _, args := range [][3]string{
		{"", "blue", "db"},
		{"prod", "", "db"},
		{"prod", "blue", ""},
	} {
		_, err := DeliveryScope(args[0], args[1], args[2])
		require.ErrorIs(t, err, ErrInvalid)
	}

	a := sampleDelivery()
	a.Prize = map[int64]uint64{5: 20, 1: 1000}
	b := sampleDelivery()
	b.Prize = map[int64]uint64{1: 1000, 5: 20}
	require.Equal(t, deliveryDigest(a), deliveryDigest(b))

	raw, err := encodePrize(a.Prize)
	require.NoError(t, err)
	require.Equal(t, `{"1":1000,"5":20}`, string(raw))

	decoded, err := decodePrize(raw)
	require.NoError(t, err)
	require.Equal(t, a.Prize, decoded)

	for _, bad := range []string{
		``, `null`, `[]`, `{}`, `{"0":1}`, `{"-1":1}`, `{"01":1}`,
		`{"1":0}`, `{"1":-5}`, `{"1":1.5}`, `{"1":"10"}`,
		`{"1":9223372036854775808}`, `{"1":1,"1":2}`, `{"1":1}{}`,
	} {
		_, err := decodePrize([]byte(bad))
		require.ErrorIs(t, err, ErrConflict, bad)
	}
}

//nolint:paralleltest // Exercises process-level PANTHEON_PAYMENT_DELIVERY lookup.
func TestDeliveryEnabledEnv(t *testing.T) {
	prev, had := os.LookupEnv(DeliveryEnv)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(DeliveryEnv, prev)
		} else {
			_ = os.Unsetenv(DeliveryEnv)
		}
	})

	require.NoError(t, os.Unsetenv(DeliveryEnv))
	enabled, err := DeliveryEnabled()
	require.NoError(t, err)
	require.False(t, enabled)

	t.Setenv(DeliveryEnv, "0")
	enabled, err = DeliveryEnabled()
	require.NoError(t, err)
	require.False(t, enabled)

	t.Setenv(DeliveryEnv, "1")
	enabled, err = DeliveryEnabled()
	require.NoError(t, err)
	require.True(t, enabled)

	for _, bad := range []string{"", "true", "false", "2", " 1", "1 "} {
		t.Setenv(DeliveryEnv, bad)
		enabled, err = DeliveryEnabled()
		require.ErrorIs(t, err, ErrInvalid, bad)
		require.False(t, enabled, bad)
	}
}
