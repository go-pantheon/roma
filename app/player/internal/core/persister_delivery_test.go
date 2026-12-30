package core

import (
	"log/slog"
	"math"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/gamedata"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"
)

func sampleDelivery(uid, seq int64, transID string) *settlement.Delivery {
	return &settlement.Delivery{
		Scope:   "DEV/blue/player",
		Store:   "AppleAppStore",
		TransID: transID,
		UID:     uid,
		Seq:     seq,
		Product: 1,
		Cents:   600,
		Prize:   map[int64]uint64{1: 10, 2: 5},
	}
}

func validReceiptBSON(uid, version, epoch int64) bson.M {
	return bson.M{
		"scope":         "DEV/blue/player",
		"store":         "AppleAppStore",
		"trans_id":      "tx-1",
		"uid":           uid,
		"seq":           int64(1),
		"product":       int64(1),
		"cents":         int64(600),
		"prize":         bson.M{"1": int64(10), "2": int64(5)},
		"version":       version,
		"epoch":         epoch,
		"boot_id":       "node",
		"activation_id": "activation",
	}
}

func TestPaymentDeliveryCommitReloadAndNormalSavePreservesProof(t *testing.T) {
	t.Parallel()
	loadAdminCatalog()
	item := gamedata.GetResourceItemData(1)
	require.NotNil(t, item)
	ctx := t.Context()
	r := &pausedUser{doc: committedPlayer(t)}
	require.NotContains(t, r.doc, deliveryReceiptField)

	load := func() *UserPersister {
		t.Helper()
		p, born, err := newUserPersister(ctx, domain.NewUserDomain(r), 17, false)
		require.NoError(t, err)
		require.False(t, born)
		return p.(*UserPersister)
	}

	// Legacy document has no receipt field and binds DeliveryValid to live persister.Valid.
	p1 := load()
	require.Nil(t, p1.user.DeliveryReceipt)
	require.Nil(t, p1.user.DeliveryConfirmed)
	require.Nil(t, p1.user.DeliveryPending)
	require.NotNil(t, p1.user.DeliveryValid)
	require.True(t, p1.user.DeliveryValid())

	// Normal save on legacy player keeps receipt absent.
	p1.user.Basic().Name = "legacy"
	require.NoError(t, p1.Save(ctx))
	require.NotContains(t, r.doc, deliveryReceiptField)
	require.Equal(t, int64(101), p1.user.Version)

	// Credit order 1 + set DeliveryPending; CAS Save atomically commits inventory + immutable proof.
	order1 := sampleDelivery(17, 1, "tx-1")
	require.NoError(t, p1.user.Storage().AddItem(item, 10))
	p1.user.DeliveryPending = order1
	require.NoError(t, p1.Save(ctx))

	wantProof1 := &settlement.DeliveryProof{
		Order:        *sampleDelivery(17, 1, "tx-1"),
		Version:      102,
		Epoch:        p1.Token().Epoch,
		BootID:       p1.Token().BootID,
		ActivationID: p1.Token().ActivationID,
	}
	require.Equal(t, int64(102), p1.user.Version)
	require.Nil(t, p1.user.DeliveryPending)
	require.Nil(t, p1.user.DeliveryConfirmed)
	require.Equal(t, wantProof1, p1.user.DeliveryReceipt)
	require.Contains(t, r.doc, deliveryReceiptField)

	// Mutating original caller order map after Save must not affect stored proof.
	order1.Prize[1] = 999
	require.Equal(t, uint64(10), p1.user.DeliveryReceipt.Order.Prize[1])

	// Normal save under the same owner preserves both historical proof and in-activation confirmed memory.
	p1.user.DeliveryConfirmed = cloneDeliveryProof(wantProof1)
	p1.user.Basic().Name = "after-delivery"
	require.NoError(t, p1.Save(ctx))
	require.Equal(t, int64(103), p1.user.Version)
	require.Equal(t, wantProof1, p1.user.DeliveryReceipt)
	require.Equal(t, wantProof1, p1.user.DeliveryConfirmed)
	require.NotContains(t, r.doc, "delivery_confirmed")
	require.NoError(t, p1.Release(ctx))

	// Takeover / reload under a new owner with higher epoch restores identical immutable proof
	// and clears in-activation confirmed memory.
	p2 := load()
	require.NotEqual(t, p1.Token(), p2.Token())
	require.False(t, p1.user.DeliveryValid())
	require.True(t, p2.user.DeliveryValid())
	require.Equal(t, wantProof1, p2.user.DeliveryReceipt)
	require.Nil(t, p2.user.DeliveryConfirmed)
	require.Equal(t, uint64(10), p2.user.Storage().Items[1].Amount())

	// Normal save under new owner must NOT overwrite historical proof's Version/Epoch/Token.
	p2.user.Basic().Name = "new-owner-normal-save"
	require.NoError(t, p2.Save(ctx))
	require.Equal(t, int64(104), p2.user.Version)
	require.Equal(t, wantProof1, p2.user.DeliveryReceipt)
	require.NoError(t, p2.Release(ctx))

	p3 := load()
	require.Equal(t, wantProof1, p3.user.DeliveryReceipt)
	require.Equal(t, "new-owner-normal-save", p3.user.Basic().Name)

	// Duplicate order key against existing receipt is rejected with zero write.
	writesBefore := len(r.writes)
	p3.user.DeliveryPending = sampleDelivery(17, 1, "tx-1")
	require.Error(t, p3.Save(ctx))
	require.Len(t, r.writes, writesBefore)
	require.Equal(t, wantProof1, p3.user.DeliveryReceipt)
	p3.user.DeliveryPending = nil

	// Next distinct order advances the single receipt slot to order 2 with new version & token
	// and clears the prior activation-local confirmed receipt cache.
	p3.user.DeliveryConfirmed = cloneDeliveryProof(wantProof1)
	order2 := sampleDelivery(17, 2, "tx-2")
	require.NoError(t, p3.user.Storage().AddItem(item, 10))
	p3.user.DeliveryPending = order2
	require.NoError(t, p3.Save(ctx))

	wantProof2 := &settlement.DeliveryProof{
		Order:        *sampleDelivery(17, 2, "tx-2"),
		Version:      105,
		Epoch:        p3.Token().Epoch,
		BootID:       p3.Token().BootID,
		ActivationID: p3.Token().ActivationID,
	}
	require.Equal(t, wantProof2, p3.user.DeliveryReceipt)
	require.Nil(t, p3.user.DeliveryConfirmed)
	require.Nil(t, p3.user.DeliveryPending)
	require.NoError(t, p3.Release(ctx))

	p4 := load()
	require.Equal(t, wantProof2, p4.user.DeliveryReceipt)
	require.Equal(t, uint64(20), p4.user.Storage().Items[1].Amount())
	require.NoError(t, p4.Release(ctx))
}

func TestPaymentDeliverySaveFailureAndUnknownFreezeAndReload(t *testing.T) {
	t.Parallel()
	loadAdminCatalog()
	item := gamedata.GetResourceItemData(1)
	require.NotNil(t, item)

	for _, committed := range []bool{false, true} {
		name := "unknown_uncommitted"
		if committed {
			name = "unknown_committed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			r := &pausedUser{doc: committedPlayer(t)}
			m, stop := NewManager(slog.Default(), &r.node, domain.NewUserDomain(r))
			defer stop()

			s, err := m.Connect(gate(ctx), 17, NewResponser(mockSendFunc))
			require.NoError(t, err)

			// Inject ambiguous Save outcome; optionally simulate Mongo having actually committed.
			order := sampleDelivery(17, 1, "tx-ambiguous")

			err = s.Call(func(c life.Context, _ *ownership.Window) error {
				u := c.(Context).User()
				require.True(t, u.DeliveryValid())
				require.NoError(t, u.Storage().AddItem(item, 10))
				u.DeliveryPending = order
				if committed {
					// Persist the exact snapshot into r.doc, then return ErrUnknown to simulate lost ack.
					set, encErr := EncodePlayerSnapshot(u, new(dbv1.UserProto))
					require.NoError(t, encErr)
					proof := &settlement.DeliveryProof{
						Order:        *order,
						Version:      101,
						Epoch:        s.Token().Epoch,
						BootID:       s.Token().BootID,
						ActivationID: s.Token().ActivationID,
					}
					receiptDoc, encErr := encodeDeliveryProof(proof, 17)
					require.NoError(t, encErr)
					set[deliveryReceiptField] = receiptDoc
					require.NoError(t, r.Save(ctx, 17, s.Token(), 100, set))
				}
				r.failure = ownership.ErrUnknown
				c.ChangedImmediately()
				return nil
			})
			require.ErrorIs(t, err, ownership.ErrUnknown)
			// Unknown write must retire node and freeze further work on old manager.
			require.False(t, r.node.Valid())
			require.Empty(t, r.releases)
			_, err = m.Connect(gate(ctx), 17, NewResponser(mockSendFunc))
			require.Error(t, err)

			// New owner reloads from storage and observes exact ground truth.
			r.node.retired.Store(false)
			r.failure = nil
			p, born, err := newUserPersister(ctx, domain.NewUserDomain(r), 17, false)
			require.NoError(t, err)
			require.False(t, born)
			up := p.(*UserPersister)
			if committed {
				require.NotNil(t, up.user.DeliveryReceipt)
				require.Equal(t, int64(101), up.user.DeliveryReceipt.Version)
				require.Equal(t, s.Token().Epoch, up.user.DeliveryReceipt.Epoch)
				require.Equal(t, s.Token().BootID, up.user.DeliveryReceipt.BootID)
				require.Equal(t, s.Token().ActivationID, up.user.DeliveryReceipt.ActivationID)
				require.Equal(t, *order, up.user.DeliveryReceipt.Order)
				require.Equal(t, uint64(10), up.user.Storage().Items[1].Amount())
			} else {
				require.Nil(t, up.user.DeliveryReceipt)
				require.Equal(t, int64(100), up.user.Version)
				require.Empty(t, up.user.Storage().Items)
			}
			require.NoError(t, p.Release(ctx))
		})
	}
}

func TestPaymentDeliverySaveRejectsTamperingAndVersionProtection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("fenced and unknown save do not mark receipt durable", func(t *testing.T) {
		t.Parallel()
		for _, saveErr := range []error{ownership.ErrFenced, ownership.ErrUnknown} {
			r := &pausedUser{doc: committedPlayer(t)}
			p, _, err := newUserPersister(ctx, domain.NewUserDomain(r), 17, false)
			require.NoError(t, err)
			up := p.(*UserPersister)
			up.user.DeliveryPending = sampleDelivery(17, 1, "tx-failed")
			r.failure = saveErr
			require.ErrorIs(t, up.Save(ctx), saveErr)
			require.Nil(t, up.user.DeliveryReceipt)
			require.NotNil(t, up.user.DeliveryPending)
			require.Equal(t, int64(100), up.user.Version)
			require.NotContains(t, r.doc, deliveryReceiptField)
		}
	})

	t.Run("mutating durable receipt or clearing it is rejected", func(t *testing.T) {
		t.Parallel()
		r := &pausedUser{doc: committedPlayer(t)}
		p, _, err := newUserPersister(ctx, domain.NewUserDomain(r), 17, false)
		require.NoError(t, err)
		up := p.(*UserPersister)
		up.user.DeliveryPending = sampleDelivery(17, 1, "tx-immutable")
		require.NoError(t, up.Save(ctx))
		writesAfterCommit := len(r.writes)

		// Mutate field on user.DeliveryReceipt.
		up.user.DeliveryReceipt.Version = 999
		require.ErrorContains(t, up.Save(ctx), deliveryReceiptField)
		require.Len(t, r.writes, writesAfterCommit)

		// Mutate prize map entry on user.DeliveryReceipt.
		up.user.DeliveryReceipt.Version = 101
		up.user.DeliveryReceipt.Order.Prize[1] = 777
		require.ErrorContains(t, up.Save(ctx), deliveryReceiptField)
		require.Len(t, r.writes, writesAfterCommit)

		// Clear user.DeliveryReceipt to nil.
		up.user.DeliveryReceipt = nil
		require.ErrorContains(t, up.Save(ctx), deliveryReceiptField)
		require.Len(t, r.writes, writesAfterCommit)
		require.NoError(t, up.Release(ctx))
	})

	t.Run("version mismatch and MaxInt64 version are rejected", func(t *testing.T) {
		t.Parallel()
		r := &pausedUser{doc: committedPlayer(t)}
		p, _, err := newUserPersister(ctx, domain.NewUserDomain(r), 17, false)
		require.NoError(t, err)
		up := p.(*UserPersister)
		up.user.Version = 101
		require.ErrorContains(t, up.Save(ctx), "version")
		require.Empty(t, r.writes)

		up.user.Version = math.MaxInt64
		up.version = math.MaxInt64
		require.ErrorContains(t, up.Save(ctx), "version")
		require.Empty(t, r.writes)
	})

	t.Run("invalid pending delivery rejected before write", func(t *testing.T) {
		t.Parallel()
		badOrders := map[string]*settlement.Delivery{
			"wrong uid":        sampleDelivery(18, 1, "tx-wrong-uid"),
			"empty prize":      {Scope: "DEV/blue/player", Store: "AppleAppStore", TransID: "tx-empty", UID: 17, Seq: 1, Product: 1, Cents: 600, Prize: map[int64]uint64{}},
			"zero prize":       {Scope: "DEV/blue/player", Store: "AppleAppStore", TransID: "tx-zero", UID: 17, Seq: 1, Product: 1, Cents: 600, Prize: map[int64]uint64{1: 0}},
			"overflow prize":   {Scope: "DEV/blue/player", Store: "AppleAppStore", TransID: "tx-big", UID: 17, Seq: 1, Product: 1, Cents: 600, Prize: map[int64]uint64{1: math.MaxInt64 + 1}},
			"negative item id": {Scope: "DEV/blue/player", Store: "AppleAppStore", TransID: "tx-neg", UID: 17, Seq: 1, Product: 1, Cents: 600, Prize: map[int64]uint64{-1: 1}},
			"empty trans id":   sampleDelivery(17, 1, ""),
		}
		for name, order := range badOrders {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := &pausedUser{doc: committedPlayer(t)}
				p, _, err := newUserPersister(ctx, domain.NewUserDomain(r), 17, false)
				require.NoError(t, err)
				up := p.(*UserPersister)
				up.user.DeliveryPending = order
				require.Error(t, up.Save(ctx))
				require.Empty(t, r.writes)
				require.Nil(t, up.user.DeliveryReceipt)
				require.NoError(t, up.Release(ctx))
			})
		}
	})
}

func TestPaymentDeliveryRejectsInvalidBSON(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mutations := map[string]func(doc bson.M){
		"null receipt":   func(doc bson.M) { doc[deliveryReceiptField] = nil },
		"bool receipt":   func(doc bson.M) { doc[deliveryReceiptField] = true },
		"string receipt": func(doc bson.M) { doc[deliveryReceiptField] = "bad" },
		"array receipt":  func(doc bson.M) { doc[deliveryReceiptField] = bson.A{} },
		"reservation receipt": func(doc bson.M) {
			doc["initializing"], doc["version"], doc["sid"], doc["modules"] = true, int64(0), int64(0), bson.M{}
			doc[deliveryReceiptField] = validReceiptBSON(17, 1, 1)
		},
		"missing scope": func(doc bson.M) { m := validReceiptBSON(17, 100, 1); delete(m, "scope"); doc[deliveryReceiptField] = m },
		"missing activation_id": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			delete(m, "activation_id")
			doc[deliveryReceiptField] = m
		},
		"extra field": func(doc bson.M) { m := validReceiptBSON(17, 100, 1); m["extra"] = 1; doc[deliveryReceiptField] = m },
		"float version": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			m["version"] = 100.0
			doc[deliveryReceiptField] = m
		},
		"string epoch": func(doc bson.M) { m := validReceiptBSON(17, 100, 1); m["epoch"] = "1"; doc[deliveryReceiptField] = m },
		"int scope": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			m["scope"] = int64(1)
			doc[deliveryReceiptField] = m
		},
		"wrong uid":           func(doc bson.M) { doc[deliveryReceiptField] = validReceiptBSON(18, 100, 1) },
		"version exceeds doc": func(doc bson.M) { doc[deliveryReceiptField] = validReceiptBSON(17, 101, 1) },
		"zero version":        func(doc bson.M) { doc[deliveryReceiptField] = validReceiptBSON(17, 0, 1) },
		"zero epoch":          func(doc bson.M) { doc[deliveryReceiptField] = validReceiptBSON(17, 100, 0) },
		"epoch exceeds owner": func(doc bson.M) {
			doc["ownership"] = bson.M{"epoch": int64(2)}
			doc[deliveryReceiptField] = validReceiptBSON(17, 100, 3)
		},
		"empty prize": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			m["prize"] = bson.M{}
			doc[deliveryReceiptField] = m
		},
		"null prize": func(doc bson.M) { m := validReceiptBSON(17, 100, 1); m["prize"] = nil; doc[deliveryReceiptField] = m },
		"zero prize amount": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			m["prize"] = bson.M{"1": int64(0)}
			doc[deliveryReceiptField] = m
		},
		"negative prize amount": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			m["prize"] = bson.M{"1": int64(-1)}
			doc[deliveryReceiptField] = m
		},
		"float prize amount": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			m["prize"] = bson.M{"1": 10.0}
			doc[deliveryReceiptField] = m
		},
		"non-canonical item key": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			m["prize"] = bson.M{"01": int64(10)}
			doc[deliveryReceiptField] = m
		},
		"plus item key": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			m["prize"] = bson.M{"+1": int64(10)}
			doc[deliveryReceiptField] = m
		},
		"zero item key": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			m["prize"] = bson.M{"0": int64(10)}
			doc[deliveryReceiptField] = m
		},
		"empty store": func(doc bson.M) { m := validReceiptBSON(17, 100, 1); m["store"] = ""; doc[deliveryReceiptField] = m },
		"non-positive cents": func(doc bson.M) {
			m := validReceiptBSON(17, 100, 1)
			m["cents"] = int64(0)
			doc[deliveryReceiptField] = m
		},
	}

	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			doc := committedPlayer(t)
			mutate(doc)
			r := &pausedUser{doc: doc}
			p, _, err := newUserPersister(ctx, domain.NewUserDomain(r), 17, true)
			require.ErrorContains(t, err, deliveryReceiptField)
			require.Nil(t, p)
			require.Empty(t, r.writes)
			require.Equal(t, []int64{doc["version"].(int64)}, r.releases)
		})
	}
}

func TestPaymentDeliveryRejectsDuplicateBSONKeys(t *testing.T) {
	t.Parallel()
	baseDoc := committedPlayer(t)
	baseRaw, err := bson.Marshal(baseDoc)
	require.NoError(t, err)

	appendReceiptField := func(t *testing.T, src bson.Raw, doc []byte) bson.Raw {
		t.Helper()
		// Strip trailing null terminator and original 4-byte length, append new doc element.
		body := append([]byte(nil), src[4:len(src)-1]...)
		body = bsoncore.AppendDocumentElement(body, deliveryReceiptField, doc)
		idx, out := bsoncore.AppendDocumentStart(nil)
		out = append(out, body...)
		out, appendErr := bsoncore.AppendDocumentEnd(out, idx)
		require.NoError(t, appendErr)
		return bson.Raw(out)
	}

	validReceiptRaw, err := bson.Marshal(validReceiptBSON(17, 100, 1))
	require.NoError(t, err)

	t.Run("duplicate root payment_delivery_receipt key", func(t *testing.T) {
		t.Parallel()
		raw := appendReceiptField(t, appendReceiptField(t, baseRaw, validReceiptRaw), validReceiptRaw)
		_, err := decodeDeliveryProof(raw, 17, 100, false)
		require.ErrorContains(t, err, deliveryReceiptField)
	})

	t.Run("duplicate field inside receipt document", func(t *testing.T) {
		t.Parallel()
		idx, dupReceipt := bsoncore.AppendDocumentStart(nil)
		dupReceipt = append(dupReceipt, validReceiptRaw[4:len(validReceiptRaw)-1]...)
		dupReceipt = bsoncore.AppendStringElement(dupReceipt, "scope", "DEV/blue/player")
		dupReceipt, endErr := bsoncore.AppendDocumentEnd(dupReceipt, idx)
		require.NoError(t, endErr)
		raw := appendReceiptField(t, baseRaw, dupReceipt)
		_, err := decodeDeliveryProof(raw, 17, 100, false)
		require.ErrorContains(t, err, deliveryReceiptField)
	})

	t.Run("duplicate key inside prize document", func(t *testing.T) {
		t.Parallel()
		pIdx, dupPrize := bsoncore.AppendDocumentStart(nil)
		dupPrize = bsoncore.AppendInt64Element(dupPrize, "1", 10)
		dupPrize = bsoncore.AppendInt64Element(dupPrize, "1", 10)
		dupPrize, endErr := bsoncore.AppendDocumentEnd(dupPrize, pIdx)
		require.NoError(t, endErr)

		m := validReceiptBSON(17, 100, 1)
		delete(m, "prize")
		partialRaw, err := bson.Marshal(m)
		require.NoError(t, err)
		rIdx, rec := bsoncore.AppendDocumentStart(nil)
		rec = append(rec, partialRaw[4:len(partialRaw)-1]...)
		rec = bsoncore.AppendDocumentElement(rec, "prize", dupPrize)
		rec, endErr = bsoncore.AppendDocumentEnd(rec, rIdx)
		require.NoError(t, endErr)

		raw := appendReceiptField(t, baseRaw, rec)
		_, err = decodeDeliveryProof(raw, 17, 100, false)
		require.ErrorContains(t, err, deliveryReceiptField)
	})
}
