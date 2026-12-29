package data

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/internal/logtest"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const dirCtxMarker = "CTX_IDENTITY_DIR_MARKER"

//nolint:paralleltest // Swaps slog.Default to capture directory warning logs.
func TestDirectoryPublishFailureLogRedacted(t *testing.T) {
	capture := logtest.NewCapture()
	prevLogger := slog.Default()
	slog.SetDefault(capture.Logger())
	defer slog.SetDefault(prevLogger)

	const playerID int64 = 991705
	tok := ownership.Token{Epoch: 1, BootID: "n", ActivationID: "a"}
	db := &committedStore{token: tok}
	idx := new(writes)
	repo := &playerStore{UserRepo: db, index: idx}
	ctx := logtest.WithIdentityMarker(t.Context(), dirCtxMarker)

	cases := []struct {
		name     string
		version  int64
		player   string
		err      error
		wantKind string
	}{
		{
			name:     "unknown error",
			version:  42,
			player:   "SECRET_NAME_ALPHA",
			err:      errors.New("SECRET_PG_ERR uid=991705"),
			wantKind: sli.ErrorOther,
		},
		{
			name:     "deadline exceeded",
			version:  43,
			player:   "SECRET_NAME_BETA",
			err:      context.DeadlineExceeded,
			wantKind: sli.ErrorTimeout,
		},
		{
			name:     "unavailable status",
			version:  44,
			player:   "SECRET_NAME_GAMMA",
			err:      status.Error(codes.Unavailable, "SECRET_BACKEND_DOWN"),
			wantKind: sli.ErrorUnavailable,
		},
	}

	for _, tc := range cases {
		idx.err = tc.err
		require.NoError(t, repo.Save(ctx, playerID, tok, tc.version, snapshot(tc.player)))
	}

	recs, raw := capture.Snapshot()
	require.Len(t, recs, len(cases), "raw logs:\n%s", raw)
	for i, tc := range cases {
		logtest.AssertSummary(t, recs[i], raw, slog.LevelWarn, "player directory update pending", "", tc.wantKind)
	}
	logtest.AssertNoForbidden(t, raw,
		"991705",
		"43",
		"44",
		"45",
		dirCtxMarker,
		"SECRET_NAME_ALPHA",
		"SECRET_NAME_BETA",
		"SECRET_NAME_GAMMA",
		"SECRET_PG_ERR",
		"SECRET_BACKEND_DOWN",
		`"id"`,
		`"version"`,
		`"error"`,
	)
}
