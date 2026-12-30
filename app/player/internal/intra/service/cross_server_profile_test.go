package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/player/internal/crossprofile"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

type stubProfileReader struct {
	calls atomic.Int32
	fn    func(context.Context, int64) (string, error)
}

func (r *stubProfileReader) ReadCommittedName(ctx context.Context, uid int64) (string, error) {
	r.calls.Add(1)
	return r.fn(ctx, uid)
}

func gateProfileCtx(t *testing.T, sourceSID string) context.Context {
	t.Helper()
	return metadata.NewIncomingContext(t.Context(), metadata.Pairs(
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, "17",
		xcontext.CtxOID, "17",
		xcontext.CtxSID, sourceSID,
		xcontext.CtxColor, "blue",
		xcontext.CtxReferer, "janus.gate.interface",
	))
}

func TestCrossServerProfileServiceConstructors(t *testing.T) {
	t.Parallel()

	sources, err := crossprofile.NewProfileSources(startup.ServerID(7), true, []int64{1})
	require.NoError(t, err)
	reader := &stubProfileReader{fn: func(context.Context, int64) (string, error) { return "ok", nil }}

	_, err = NewCrossServerProfileService(nil, sources)
	require.Error(t, err)
	_, err = NewCrossServerProfileService(reader, crossprofile.ProfileSources{})
	require.ErrorIs(t, err, startup.ErrInvalidServerID)

	_, err = NewCrossServerProfileServiceWithColor(reader, sources, "")
	require.Error(t, err)
	_, err = NewCrossServerProfileServiceWithColor(nil, sources, "blue")
	require.Error(t, err)
	_, err = NewCrossServerProfileServiceWithColor(reader, crossprofile.ProfileSources{}, "blue")
	require.ErrorIs(t, err, startup.ErrInvalidServerID)

	svc, err := NewCrossServerProfileServiceWithColor(reader, sources, "blue")
	require.NoError(t, err)
	require.NotNil(t, svc)
}

func TestCrossServerProfileServiceReadAndRejections(t *testing.T) {
	t.Parallel()

	sources7, err := crossprofile.NewProfileSources(startup.ServerID(7), true, []int64{1})
	require.NoError(t, err)

	t.Run("allowed_1_to_7_reads_committed_name", func(t *testing.T) {
		t.Parallel()
		reader := &stubProfileReader{fn: func(_ context.Context, uid int64) (string, error) {
			require.Equal(t, int64(17), uid)
			return "七服昵称", nil
		}}
		svc, err := NewCrossServerProfileServiceWithColor(reader, sources7, "blue")
		require.NoError(t, err)

		resp, err := svc.ReadCrossServerSelfProfile(
			gateProfileCtx(t, "1"),
			&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
		)
		require.NoError(t, err)
		require.Equal(t, int64(7), resp.GetSid())
		require.Equal(t, "七服昵称", resp.GetName())
		require.EqualValues(t, 1, reader.calls.Load())

		// Five required Gate metadata keys without CtxReferer/CtxGateReferer also succeed.
		fiveOnlyCtx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(
			xcontext.CtxStatus, "1",
			xcontext.CtxUID, "17",
			xcontext.CtxOID, "17",
			xcontext.CtxSID, "1",
			xcontext.CtxColor, "blue",
		))
		resp, err = svc.ReadCrossServerSelfProfile(
			fiveOnlyCtx,
			&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
		)
		require.NoError(t, err)
		require.Equal(t, int64(7), resp.GetSid())
		require.Equal(t, "七服昵称", resp.GetName())
		require.EqualValues(t, 2, reader.calls.Load())
	})

	t.Run("default_disabled_and_reverse_direction_forbidden_zero_reads", func(t *testing.T) {
		t.Parallel()
		disabled1, err := crossprofile.NewProfileSources(startup.ServerID(1), true, nil)
		require.NoError(t, err)
		reader := &stubProfileReader{fn: func(context.Context, int64) (string, error) {
			t.Fatal("reader must not be called when source is not allowed")
			return "", nil
		}}
		svc1, err := NewCrossServerProfileServiceWithColor(reader, disabled1, "blue")
		require.NoError(t, err)

		_, err = svc1.ReadCrossServerSelfProfile(
			gateProfileCtx(t, "7"),
			&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 1},
		)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Zero(t, reader.calls.Load())
	})

	t.Run("unlisted_source_wrong_target_same_server_and_unknown_fields_zero_reads", func(t *testing.T) {
		t.Parallel()
		reader := &stubProfileReader{fn: func(context.Context, int64) (string, error) {
			t.Fatal("reader must not be called on rejected request")
			return "", nil
		}}
		svc7, err := NewCrossServerProfileServiceWithColor(reader, sources7, "blue")
		require.NoError(t, err)

		// Source SID 2 is not in PANTHEON_PROFILE_SOURCES=1.
		_, err = svc7.ReadCrossServerSelfProfile(
			gateProfileCtx(t, "2"),
			&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
		)
		require.Equal(t, codes.PermissionDenied, status.Code(err))

		// Target SID mismatch (server 7 receives target_sid=9).
		_, err = svc7.ReadCrossServerSelfProfile(
			gateProfileCtx(t, "1"),
			&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 9},
		)
		require.Equal(t, codes.PermissionDenied, status.Code(err))

		// Same-server request (7 -> 7).
		_, err = svc7.ReadCrossServerSelfProfile(
			gateProfileCtx(t, "7"),
			&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
		)
		require.Equal(t, codes.PermissionDenied, status.Code(err))

		// Unknown protobuf field rejected.
		raw, err := proto.Marshal(&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7})
		require.NoError(t, err)
		raw = protowire.AppendTag(raw, 3, protowire.VarintType)
		raw = protowire.AppendVarint(raw, 42)
		unknownReq := new(intrav1.ReadCrossServerSelfProfileRequest)
		require.NoError(t, proto.Unmarshal(raw, unknownReq))
		_, err = svc7.ReadCrossServerSelfProfile(
			gateProfileCtx(t, "1"),
			unknownReq,
		)
		require.Equal(t, codes.InvalidArgument, status.Code(err))

		// Non-positive target_sid rejected.
		_, err = svc7.ReadCrossServerSelfProfile(
			gateProfileCtx(t, "1"),
			&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 0},
		)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Zero(t, reader.calls.Load())
	})

	t.Run("reader_error_status_mapping_without_secret_leak", func(t *testing.T) {
		t.Parallel()
		const sentinel = "MONGO-DSN-DETAIL-MARKER"
		cases := []struct {
			name     string
			err      error
			wantCode codes.Code
		}{
			{name: "not_found", err: crossprofile.ErrNotFound, wantCode: codes.NotFound},
			{name: "wrong_server", err: ownership.ErrWrongServer, wantCode: codes.PermissionDenied},
			{name: "deadline", err: context.DeadlineExceeded, wantCode: codes.DeadlineExceeded},
			{name: "canceled", err: context.Canceled, wantCode: codes.Canceled},
			{name: "corrupt", err: crossprofile.ErrCorruptSnapshot, wantCode: codes.Unavailable},
			{name: "db_error", err: errors.New(sentinel), wantCode: codes.Unavailable},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				reader := &stubProfileReader{fn: func(context.Context, int64) (string, error) {
					return "", tc.err
				}}
				svc7, err := NewCrossServerProfileServiceWithColor(reader, sources7, "blue")
				require.NoError(t, err)

				_, err = svc7.ReadCrossServerSelfProfile(
					gateProfileCtx(t, "1"),
					&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
				)
				require.Equal(t, tc.wantCode, status.Code(err))
				require.NotContains(t, err.Error(), sentinel)
				require.EqualValues(t, 1, reader.calls.Load())
			})
		}
	})
}
