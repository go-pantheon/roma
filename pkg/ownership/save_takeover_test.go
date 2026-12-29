package ownership

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type takeoverNode struct {
	testNode
	boot string
}

func (n *takeoverNode) BootID() string { return n.boot }

func (n *takeoverNode) Alive(_ context.Context, id string) (bool, error) {
	return id == n.boot || n.otherAlive, nil
}

// The test goroutine orders the writes. Use the production predicates and
// updates for this single open account, without a second fencing rule.
type takeoverAccount struct {
	raw    bson.Raw
	writes int
}

func (a *takeoverAccount) read(id int64) (bson.Raw, error) {
	if a.raw == nil || id != 17 {
		return nil, ErrMissing
	}
	return a.raw, nil
}

func (a *takeoverAccount) apply(t *testing.T, o *operation) (bson.Raw, error) {
	t.Helper()
	a.writes++
	if a.raw == nil {
		require.Zero(t, o.before)
		a.raw = o.data
		return a.raw, nil
	}
	filter, update := o.mutation("id")
	var row bson.M
	require.NoError(t, bson.Unmarshal(a.raw, &row))
	var meta bson.M
	require.NoError(t, bson.Unmarshal(a.raw.Lookup("ownership").Document(), &meta))
	row["ownership"] = meta
	require.Equal(t, o.before.Epoch, filter["ownership.epoch"])
	require.Equal(t, o.before.BootID, filter["ownership.boot"])
	require.Equal(t, o.before.ActivationID, filter["ownership.activation"])
	if !o.acquiring() {
		require.Equal(t, o.version, filter["version"])
	}
	if filter["id"] != row["id"] || filter["ownership.epoch"] != meta["epoch"] ||
		filter["ownership.boot"] != meta["boot"] || filter["ownership.activation"] != meta["activation"] {
		return nil, ErrFenced
	}
	if version, ok := filter["version"]; ok && version != row["version"] {
		return nil, ErrFenced
	}

	var set bson.M
	if o.before == o.after {
		require.NoError(t, bson.Unmarshal(update["$set"].(bson.Raw), &set))
		row["balance"] = set["balance"]
		meta["commit"], meta["digest"] = set["ownership.commit"], set["ownership.digest"]
		row["version"] = row["version"].(int64) + update["$inc"].(bson.M)["version"].(int64)
	} else {
		set = update["$set"].(bson.M)
		meta["boot"], meta["activation"], meta["change"] = set["ownership.boot"], set["ownership.activation"], set["ownership.change"]
		if o.acquiring() {
			meta["epoch"] = meta["epoch"].(int64) + update["$inc"].(bson.M)["ownership.epoch"].(int64)
		}
	}
	raw, err := bson.Marshal(row)
	require.NoError(t, err)
	a.raw = raw
	return raw, nil
}

func checkAccount(t *testing.T, raw bson.Raw, token Token, version, balance int64) {
	t.Helper()
	r, err := decode(raw, "id", 17)
	require.NoError(t, err)
	require.Equal(t, token, r.token)
	require.Equal(t, version, r.version)
	require.Equal(t, balance, raw.Lookup("balance").Int64())
	require.False(t, r.closed)
}

type saveTakeoverCase struct {
	name                          string
	saveFirst, lostReply, retired bool
}

func TestInFlightSaveTakeover(t *testing.T) {
	t.Parallel()
	for _, tc := range []saveTakeoverCase{
		{name: "save_before_takeover_late_ack", saveFirst: true},
		{name: "save_before_takeover_lost_ack", saveFirst: true, lostReply: true},
		{name: "save_before_takeover_retired_at_ack", saveFirst: true, retired: true},
		{name: "takeover_before_save_same_version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, tc.run)
		})
	}
}

func (tc saveTakeoverCase) run(t *testing.T) {
	ctx := t.Context()
	account := new(takeoverAccount)
	db := script{load: account.read, apply: func(o *operation) (bson.Raw, error) { return account.apply(t, o) }}
	old := fixture(db)
	old.node = &takeoverNode{boot: "old"}
	first, raw, err := old.Acquire(ctx, 17, bson.M{"version": int64(1), "balance": int64(100)})
	require.NoError(t, err)
	require.Equal(t, "old", first.BootID)
	require.EqualValues(t, 1, first.Epoch)
	require.NotEmpty(t, first.ActivationID)
	require.True(t, old.Valid(first))
	checkAccount(t, raw, first, 1, 100)

	// Separate issue, conditional write and delivery of the old response.
	issued := make(chan *operation, 1)
	reply := make(chan error, 1)
	defer close(reply)
	proofReads := 0
	old.db = script{load: func(id int64) (bson.Raw, error) {
		proofReads++
		return account.read(id)
	}, apply: func(o *operation) (bson.Raw, error) {
		issued <- o
		return nil, <-reply
	}}
	done := make(chan error, 1)
	go func() { done <- old.Save(ctx, 17, first, 1, bson.M{"balance": int64(94)}) }()
	synctest.Wait()
	require.Len(t, issued, 1)
	save := <-issued
	require.Equal(t, first, save.before)
	require.Equal(t, first, save.after)
	require.EqualValues(t, 1, save.version)

	// The successor sees the old boot absent. The old process has not
	// yet learned that it lost ownership.
	next := fixture(db)
	version, balance := int64(1), int64(100)
	next.db = script{load: account.read, apply: func(o *operation) (bson.Raw, error) {
		require.Equal(t, first, o.before)
		checkAccount(t, account.raw, first, 1, 100)
		if tc.saveFirst {
			_, err := db.apply(save)
			require.NoError(t, err)
			version, balance = 2, 94
			checkAccount(t, account.raw, first, version, balance)
		}
		return db.apply(o)
	}}
	second, inherited, err := next.Acquire(ctx, 17, nil)
	require.NoError(t, err)
	next.db = db
	require.Equal(t, next.node.BootID(), second.BootID)
	require.NotEqual(t, first.BootID, second.BootID)
	require.EqualValues(t, 2, second.Epoch)
	require.NotEmpty(t, second.ActivationID)
	require.NotEqual(t, first.ActivationID, second.ActivationID)
	checkAccount(t, inherited, second, version, balance)
	require.True(t, next.Valid(second))
	require.Empty(t, done)

	var response error
	if !tc.saveFirst {
		_, response = db.apply(save)
		require.ErrorIs(t, response, ErrFenced)
	} else {
		require.Equal(t, save.receipt, inherited.Lookup("ownership", "commit").StringValue())
		require.Equal(t, save.digest, inherited.Lookup("ownership", "digest").StringValue())
	}
	if tc.retired {
		old.node.Retire()
	}
	if tc.lostReply {
		response = context.DeadlineExceeded
	}
	reply <- response
	synctest.Wait()
	require.Len(t, done, 1)
	old.db = db
	require.Equal(t, 3, account.writes)
	require.Equal(t, tc.lostReply || !tc.saveFirst, proofReads > 0)
	require.Equal(t, !tc.retired, old.node.Valid())
	wantWrites := 3
	if tc.saveFirst && !tc.lostReply && !tc.retired {
		// A late success confirms the historical write only.
		require.NoError(t, <-done)
		wantWrites++
	} else {
		require.ErrorIs(t, <-done, ErrFenced)
		require.False(t, old.Valid(first))
	}

	// Match the current version so a stale write cannot be rejected
	// merely because a business version changed.
	require.ErrorIs(t, old.Save(ctx, 17, first, version, bson.M{"balance": int64(0)}), ErrFenced)
	require.False(t, old.Valid(first))
	require.ErrorIs(t, old.Release(ctx, 17, first, version), ErrFenced)
	require.Equal(t, wantWrites, account.writes)
	require.Equal(t, inherited, account.raw)
	require.True(t, next.Valid(second))
	require.NoError(t, next.Save(ctx, 17, second, version, bson.M{"balance": balance + 10}))
	checkAccount(t, account.raw, second, version+1, balance+10)
	require.NoError(t, next.Release(ctx, 17, second, version+1))
	require.False(t, next.Valid(second))
	require.Equal(t, wantWrites+2, account.writes)
	checkAccount(t, account.raw, Token{Epoch: 2}, version+1, balance+10)
}
