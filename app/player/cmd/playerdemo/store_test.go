package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestMain(m *testing.M) {
	initProfile()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

func TestMemoryUserRepoBSONCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-copy")
	repo := newMemoryUserRepo(node, false)

	create := bson.M{
		"version":        int64(0),
		"sid":            int64(0),
		"server_version": "demo",
		"modules":        bson.M{"basic": bson.M{"basic": bson.M{"name": "orig"}}},
		"initializing":   true,
	}
	tok, raw, err := repo.Acquire(ctx, demoUID, create)
	if err != nil {
		t.Fatalf("acquire create: %v", err)
	}
	// Mutating caller's create doc or returned raw must not mutate stored BSON.
	create["modules"].(bson.M)["basic"].(bson.M)["basic"].(bson.M)["name"] = "mutated"
	raw[0] ^= 0xff
	doc, err := repo.Doc()
	if err != nil {
		t.Fatalf("doc after acquire: %v", err)
	}
	if got := doc["modules"].(bson.M)["basic"].(bson.M)["basic"].(bson.M)["name"]; got != "orig" {
		t.Fatalf("acquire did not copy BSON doc: got %v", got)
	}

	set := bson.M{
		"sid":            int64(1),
		"server_version": "demo",
		"modules":        bson.M{"basic": bson.M{"basic": bson.M{"name": "saved"}}},
		"initializing":   false,
	}
	if err := repo.Save(ctx, demoUID, tok, 0, set); err != nil {
		t.Fatalf("save valid: %v", err)
	}
	// Mutating caller's set after Save must not mutate stored BSON.
	set["modules"].(bson.M)["basic"].(bson.M)["basic"].(bson.M)["name"] = "tampered"
	doc, err = repo.Doc()
	if err != nil {
		t.Fatalf("doc after save: %v", err)
	}
	if got := doc["modules"].(bson.M)["basic"].(bson.M)["basic"].(bson.M)["name"]; got != "saved" {
		t.Fatalf("save did not copy BSON doc: got %v", got)
	}
}

func TestMemoryUserRepoFencing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	node := newLocalNode("boot-1")
	repo := newMemoryUserRepo(node, false)

	// Missing without create and wrong UID rejected.
	if _, _, err := repo.Acquire(ctx, demoUID, nil); !errors.Is(err, ownership.ErrMissing) {
		t.Fatalf("acquire missing = %v, want ErrMissing", err)
	}
	if _, _, err := repo.Acquire(ctx, 18, bson.M{"version": int64(0)}); !errors.Is(err, ownership.ErrMissing) {
		t.Fatalf("acquire wrong uid = %v, want ErrMissing", err)
	}

	create := bson.M{"version": int64(0), "sid": int64(0), "server_version": "demo", "modules": bson.M{}, "initializing": true}
	tok, _, err := repo.Acquire(ctx, demoUID, create)
	if err != nil {
		t.Fatalf("acquire create: %v", err)
	}
	if tok.Epoch != 1 || tok.BootID != "boot-1" || tok.ActivationID == "" || !repo.Valid(tok) || !repo.Held() {
		t.Fatalf("unexpected token=%+v held=%t", tok, repo.Held())
	}

	var owned *ownership.OwnedError
	if _, _, err := repo.Acquire(ctx, demoUID, create); !errors.As(err, &owned) || owned.BootID != "boot-1" {
		t.Fatalf("double acquire = %v, want OwnedError(boot-1)", err)
	}

	// Illegal field, wrong UID, wrong token, wrong version rejected.
	if err := repo.Save(ctx, demoUID, tok, 0, bson.M{"version": int64(2)}); err == nil {
		t.Fatal("save with illegal version field succeeded")
	}
	badTok := tok
	badTok.ActivationID = "other"
	set := bson.M{"sid": int64(1), "server_version": "demo", "modules": bson.M{}, "initializing": false}
	if err := repo.Save(ctx, 18, tok, 0, set); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save wrong uid = %v, want ErrFenced", err)
	}
	if err := repo.Save(ctx, demoUID, badTok, 0, set); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save wrong token = %v, want ErrFenced", err)
	}
	if err := repo.Save(ctx, demoUID, tok, 1, set); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("save wrong version = %v, want ErrFenced", err)
	}
	if err := repo.Save(ctx, demoUID, tok, 0, set); err != nil {
		t.Fatalf("save valid: %v", err)
	}

	// Release fencing checks.
	if err := repo.Release(ctx, demoUID, tok, 0); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("release stale version = %v, want ErrFenced", err)
	}
	if err := repo.Release(ctx, demoUID, badTok, 1); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("release wrong token = %v, want ErrFenced", err)
	}
	if err := repo.Release(ctx, demoUID, tok, 1); err != nil {
		t.Fatalf("release valid: %v", err)
	}
	if repo.Valid(tok) || repo.Held() {
		t.Fatal("token must be invalid and unheld after release")
	}
	snap := repo.Snapshot()
	if snap.acquires != 1 || snap.saves != 1 || snap.releases != 1 || snap.version != 1 || snap.lastToken != tok || snap.releaseToken != tok {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// Retired node and canceled context reject ops.
	node.Retire()
	if _, _, err := repo.Acquire(ctx, demoUID, nil); !errors.Is(err, ownership.ErrFenced) {
		t.Fatalf("acquire after retire = %v, want ErrFenced", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := repo.Acquire(canceled, demoUID, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire canceled = %v, want context.Canceled", err)
	}
}

func makeValidOutcomeFixture() (ownership.Token, time.Time, []ackRecord, repoSnapshot) {
	tok := ownership.Token{Epoch: 1, BootID: "boot-1", ActivationID: "act-1"}
	closedAt := time.Unix(1700000000, 0)
	acks := []ackRecord{
		{uid: demoUID, envUID: demoUID, session: "s1", token: tok, at: closedAt.Add(time.Second), releaseSeen: 0, heldAtAck: true},
		{uid: demoUID, envUID: demoUID, session: "s2", token: tok, at: closedAt.Add(2 * time.Second), releaseSeen: 0, heldAtAck: true},
	}
	snap := repoSnapshot{
		acquires:     1,
		saves:        1,
		releases:     1,
		version:      1,
		lastToken:    tok,
		releaseToken: tok,
		held:         false,
		exists:       true,
	}
	return tok, closedAt, acks, snap
}

func TestVerifyDemoOutcomeNegativeCases(t *testing.T) {
	t.Parallel()
	tok, closedAt, acks, snap := makeValidOutcomeFixture()
	if err := verifyDemoOutcome(demoUID, tok, closedAt, reconnectWindow, true, acks, snap); err != nil {
		t.Fatalf("valid outcome rejected: %v", err)
	}

	cases := []struct {
		name      string
		nodeValid bool
		alter     func(*ownership.Token, time.Time, *[]ackRecord, *repoSnapshot)
	}{
		{name: "node_retired", nodeValid: false},
		{
			name: "missing_all_acks", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, a *[]ackRecord, _ *repoSnapshot) { *a = nil },
		},
		{
			name: "only_one_ack", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, a *[]ackRecord, _ *repoSnapshot) { *a = (*a)[:1] },
		},
		{
			name: "duplicate_session", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, a *[]ackRecord, _ *repoSnapshot) {
				(*a)[1].session = (*a)[0].session
			},
		},
		{
			name: "wrong_ack_uid", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, a *[]ackRecord, _ *repoSnapshot) { (*a)[0].uid = 18 },
		},
		{
			name: "wrong_ack_token", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, a *[]ackRecord, _ *repoSnapshot) { (*a)[1].token.Epoch = 2 },
		},
		{
			name: "ack_before_close", nodeValid: true,
			alter: func(_ *ownership.Token, c time.Time, a *[]ackRecord, _ *repoSnapshot) {
				(*a)[0].at = c.Add(-time.Millisecond)
			},
		},
		{
			name: "ack_after_15s_window", nodeValid: true,
			alter: func(_ *ownership.Token, c time.Time, a *[]ackRecord, _ *repoSnapshot) {
				(*a)[1].at = c.Add(reconnectWindow + time.Millisecond)
			},
		},
		{
			name: "ack_after_release", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, a *[]ackRecord, _ *repoSnapshot) { (*a)[1].releaseSeen = 1 },
		},
		{
			name: "ack_unheld", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, a *[]ackRecord, _ *repoSnapshot) { (*a)[1].heldAtAck = false },
		},
		{
			name: "acquire_count_two", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, _ *[]ackRecord, s *repoSnapshot) { s.acquires = 2 },
		},
		{
			name: "save_count_two", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, _ *[]ackRecord, s *repoSnapshot) { s.saves = 2 },
		},
		{
			name: "release_missing", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, _ *[]ackRecord, s *repoSnapshot) { s.releases = 0 },
		},
		{
			name: "still_held", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, _ *[]ackRecord, s *repoSnapshot) { s.held = true },
		},
		{
			name: "version_not_one", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, _ *[]ackRecord, s *repoSnapshot) { s.version = 2 },
		},
		{
			name: "release_token_mismatch", nodeValid: true,
			alter: func(_ *ownership.Token, _ time.Time, _ *[]ackRecord, s *repoSnapshot) {
				s.releaseToken.ActivationID = "other"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tok, c, a, s := makeValidOutcomeFixture()
			if tc.alter != nil {
				tc.alter(&tok, c, &a, &s)
			}
			if err := verifyDemoOutcome(demoUID, tok, c, reconnectWindow, tc.nodeValid, a, s); err == nil {
				t.Fatalf("case %s unexpectedly passed", tc.name)
			}
		})
	}
}
