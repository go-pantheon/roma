package crossprofile

import (
	"context"
	"strings"
	"testing"

	kratosmd "github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func TestResolveProfileSources(t *testing.T) {
	t.Parallel()

	unset := func(string) (string, bool) { return "", false }

	s, err := ResolveProfileSources(unset, startup.ServerID(7), false)
	require.NoError(t, err)
	require.False(t, s.Enabled())
	require.False(t, s.Allows(1))
	require.Nil(t, s.Sources())

	s, err = ResolveProfileSources(unset, startup.ServerID(7), true)
	require.NoError(t, err)
	require.False(t, s.Enabled())
	require.True(t, s.MultiSID())
	require.False(t, s.Allows(1))

	// Single-server mode must reject any explicit PANTHEON_PROFILE_SOURCES.
	for _, raw := range []string{"", "1", "1,2"} {
		_, err = ResolveProfileSources(func(k string) (string, bool) {
			return raw, k == EnvProfileSources
		}, startup.ServerID(7), false)
		require.ErrorIs(t, err, ErrInvalidProfileSources)
		require.ErrorIs(t, err, ErrProfileSourcesRequiresMultiSID)
	}

	// Valid multi-SID allowlist.
	s, err = ResolveProfileSources(func(k string) (string, bool) {
		return "5,1,3", k == EnvProfileSources
	}, startup.ServerID(7), true)
	require.NoError(t, err)
	require.True(t, s.Enabled())
	require.Equal(t, startup.ServerID(7), s.LocalSID())
	require.Equal(t, []int64{1, 3, 5}, s.Sources())
	require.True(t, s.Allows(1))
	require.True(t, s.Allows(3))
	require.True(t, s.Allows(5))
	require.False(t, s.Allows(2))
	require.False(t, s.Allows(7))
	require.False(t, s.Allows(0))
	require.False(t, s.Allows(-1))

	// Invalid multi-SID values: empty, malformed, zero, negative, non-canonical, self, duplicate.
	for _, raw := range []string{
		"",
		" ",
		"1,",
		",1",
		"1,,2",
		" 1",
		"1 ",
		"1, 2",
		"0",
		"-1",
		"+1",
		"01",
		"abc",
		"9223372036854775808",
		"7",
		"1,7",
		"1,1",
		"1,2,1",
	} {
		_, err = ResolveProfileSources(func(k string) (string, bool) {
			return raw, k == EnvProfileSources
		}, startup.ServerID(7), true)
		require.ErrorIs(t, err, ErrInvalidProfileSources, "raw=%q", raw)
	}

	// Invalid local SID.
	_, err = ResolveProfileSources(unset, startup.ServerID(0), true)
	require.ErrorIs(t, err, startup.ErrInvalidServerID)
}

func TestNewProfileSources(t *testing.T) {
	t.Parallel()

	_, err := NewProfileSources(startup.ServerID(0), true, []int64{1})
	require.ErrorIs(t, err, startup.ErrInvalidServerID)

	_, err = NewProfileSources(startup.ServerID(7), false, []int64{1})
	require.ErrorIs(t, err, ErrProfileSourcesRequiresMultiSID)

	s, err := NewProfileSources(startup.ServerID(7), false, nil)
	require.NoError(t, err)
	require.False(t, s.Enabled())

	s, err = NewProfileSources(startup.ServerID(7), true, []int64{3, 1})
	require.NoError(t, err)
	require.True(t, s.Enabled())
	require.Equal(t, []int64{1, 3}, s.Sources())

	for _, bad := range [][]int64{{0}, {-1}, {7}, {1, 7}, {1, 1}} {
		_, err = NewProfileSources(startup.ServerID(7), true, bad)
		require.ErrorIs(t, err, ErrInvalidProfileSources, "sources=%v", bad)
	}
}

func validOwnershipDoc() bson.M {
	return bson.M{
		"epoch":      int64(2),
		"boot":       "boot-7",
		"activation": "act-1",
		"change":     "act-1",
		"commit":     "save-1",
		"digest":     strings.Repeat("ab", 32),
	}
}

func committedDoc(uid, sid, version int64, name string) bson.M {
	return bson.M{
		"id":           uid,
		"sid":          sid,
		"version":      version,
		"initializing": false,
		"ownership":    validOwnershipDoc(),
		"modules": bson.M{
			"basic": bson.M{
				"basic": bson.M{
					"name": name,
				},
			},
		},
	}
}

func marshalDoc(t *testing.T, doc bson.M) bson.Raw {
	t.Helper()
	raw, err := bson.Marshal(doc)
	require.NoError(t, err)
	return raw
}

func TestParseCommittedName(t *testing.T) {
	t.Parallel()

	// Happy path on SID 7.
	name, err := ParseCommittedName(marshalDoc(t, committedDoc(17, 7, 3, "玩家七号")), 17, startup.ServerID(7))
	require.NoError(t, err)
	require.Equal(t, "玩家七号", name)

	// Empty committed nickname is valid.
	name, err = ParseCommittedName(marshalDoc(t, committedDoc(17, 7, 1, "")), 17, startup.ServerID(7))
	require.NoError(t, err)
	require.Equal(t, "", name)

	// Legacy sid=0 committed doc is allowed on SID 1 only.
	name, err = ParseCommittedName(marshalDoc(t, committedDoc(17, 0, 2, "老一服")), 17, startup.ServerID(1))
	require.NoError(t, err)
	require.Equal(t, "老一服", name)

	// Legacy sid=0 committed doc on SID 7 must be rejected as wrong server.
	_, err = ParseCommittedName(marshalDoc(t, committedDoc(17, 0, 2, "老一服")), 17, startup.ServerID(7))
	require.ErrorIs(t, err, ownership.ErrWrongServer)

	// Wrong-SID committed doc must be rejected.
	_, err = ParseCommittedName(marshalDoc(t, committedDoc(17, 1, 2, "一服名")), 17, startup.ServerID(7))
	require.ErrorIs(t, err, ownership.ErrWrongServer)
	_, err = ParseCommittedName(marshalDoc(t, committedDoc(17, 7, 2, "七服名")), 17, startup.ServerID(1))
	require.ErrorIs(t, err, ownership.ErrWrongServer)

	// Initializing reservation -> ErrNotFound.
	initDoc := bson.M{
		"id":           int64(17),
		"sid":          int64(0),
		"version":      int64(0),
		"initializing": true,
		"ownership":    bson.M{"epoch": int64(1), "boot": "b", "activation": "a", "change": "a"},
		"modules":      bson.M{},
	}
	_, err = ParseCommittedName(marshalDoc(t, initDoc), 17, startup.ServerID(7))
	require.ErrorIs(t, err, ErrNotFound)

	// Closed player -> ErrNotFound.
	closedDoc := committedDoc(17, 7, 2, "closed")
	closedDoc["closed"] = true
	_, err = ParseCommittedName(marshalDoc(t, closedDoc), 17, startup.ServerID(7))
	require.ErrorIs(t, err, ErrNotFound)

	// Corrupt snapshots.
	corruptCases := map[string]bson.M{
		"uid_mismatch":        committedDoc(18, 7, 2, "x"),
		"negative_sid":        committedDoc(17, -7, 2, "x"),
		"negative_version":    committedDoc(17, 7, -1, "x"),
		"init_with_sid":       {"id": int64(17), "sid": int64(7), "version": int64(0), "initializing": true},
		"init_version_skew":   {"id": int64(17), "sid": int64(0), "version": int64(1), "initializing": true},
		"committed_version_0": {"id": int64(17), "sid": int64(7), "version": int64(0), "initializing": false},
		"bad_closed_type": func() bson.M {
			d := committedDoc(17, 7, 2, "x")
			d["closed"] = "yes"
			return d
		}(),
		"bad_ownership": func() bson.M {
			d := committedDoc(17, 7, 2, "x")
			d["ownership"] = bson.M{"epoch": int64(0)}
			return d
		}(),
		"missing_name": func() bson.M {
			d := committedDoc(17, 7, 2, "x")
			d["modules"] = bson.M{"basic": bson.M{"basic": bson.M{}}}
			return d
		}(),
		"non_string_name": func() bson.M {
			d := committedDoc(17, 7, 2, "x")
			d["modules"] = bson.M{"basic": bson.M{"basic": bson.M{"name": int64(123)}}}
			return d
		}(),
	}
	for tcName, doc := range corruptCases {
		_, err = ParseCommittedName(marshalDoc(t, doc), 17, startup.ServerID(7))
		require.ErrorIs(t, err, ErrCorruptSnapshot, tcName)
	}

	// Argument validation.
	_, err = ParseCommittedName(marshalDoc(t, committedDoc(17, 7, 2, "x")), 0, startup.ServerID(7))
	require.ErrorIs(t, err, ErrInvalidRequest)
	_, err = ParseCommittedName(marshalDoc(t, committedDoc(17, 7, 2, "x")), 17, startup.ServerID(0))
	require.ErrorIs(t, err, startup.ErrInvalidServerID)
}

func TestMongoReaderConstructionAndPrimaryOptions(t *testing.T) {
	t.Parallel()

	_, err := NewMongoReader(nil, startup.ServerID(7))
	require.Error(t, err)
	_, err = NewMongoCollectionReader(nil, startup.ServerID(7))
	require.Error(t, err)

	cli, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Disconnect(context.Background()) })

	db := cli.Database("pantheon_s7")
	_, err = NewMongoReader(db, startup.ServerID(0))
	require.ErrorIs(t, err, startup.ErrInvalidServerID)

	r, err := NewMongoReader(db, startup.ServerID(7))
	require.NoError(t, err)
	mr, ok := r.(*MongoReader)
	require.True(t, ok)
	require.Equal(t, userCollectionName, mr.coll.Name())
	require.Equal(t, startup.ServerID(7), mr.localSID)
	require.Equal(t, ReadTimeout, mr.timeout)

	cr, err := NewMongoCollectionReader(db.Collection(userCollectionName), startup.ServerID(7))
	require.NoError(t, err)
	require.Equal(t, userCollectionName, cr.coll.Name())
	require.Equal(t, ReadTimeout, cr.timeout)

	// Invalid uid fails before touching Mongo.
	_, err = mr.ReadCommittedName(t.Context(), 0)
	require.ErrorIs(t, err, ErrInvalidRequest)
}

func validGateIncomingCtx(t *testing.T, uid, oid, sid, color, referer string) context.Context {
	t.Helper()
	md := grpcmd.Pairs(
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, uid,
		xcontext.CtxOID, oid,
		xcontext.CtxSID, sid,
		xcontext.CtxColor, color,
		xcontext.CtxReferer, referer,
	)
	return grpcmd.NewIncomingContext(t.Context(), md)
}

func TestValidateIncoming(t *testing.T) {
	t.Parallel()

	req := &intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7}
	ctx := validGateIncomingCtx(t, "17", "17", "1", "blue", "janus.gate.interface")

	// Five required Gate metadata keys without CtxReferer or CtxGateReferer must succeed.
	fiveOnlyCtx := grpcmd.NewIncomingContext(t.Context(), grpcmd.Pairs(
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, "17",
		xcontext.CtxOID, "17",
		xcontext.CtxSID, "1",
		xcontext.CtxColor, "blue",
	))
	caller, err := ValidateIncoming(fiveOnlyCtx, req, "blue")
	require.NoError(t, err)
	require.Equal(t, Caller{
		UID:       17,
		SourceSID: 1,
		TargetSID: 7,
		Color:     "blue",
		Referer:   "",
	}, caller)

	// Optional referer accepted when single and printable.
	caller, err = ValidateIncoming(ctx, req, "blue")
	require.NoError(t, err)
	require.Equal(t, Caller{
		UID:       17,
		SourceSID: 1,
		TargetSID: 7,
		Color:     "blue",
		Referer:   "janus.gate.interface",
	}, caller)

	// Optional gate referer accepted when single and printable.
	withGateRef := grpcmd.NewIncomingContext(t.Context(), grpcmd.Pairs(
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, "17",
		xcontext.CtxOID, "17",
		xcontext.CtxSID, "1",
		xcontext.CtxColor, "blue",
		xcontext.CtxReferer, "grpc://127.0.0.1:9100#1",
		xcontext.CtxGateReferer, "grpc://127.0.0.1:9100#1",
	))
	_, err = ValidateIncoming(withGateRef, req, "blue")
	require.NoError(t, err)

	// Unknown protobuf fields rejected with InvalidArgument.
	wireBytes, err := proto.Marshal(req)
	require.NoError(t, err)
	wireBytes = protowire.AppendTag(wireBytes, 2, protowire.VarintType)
	wireBytes = protowire.AppendVarint(wireBytes, 99)
	unknownReq := new(intrav1.ReadCrossServerSelfProfileRequest)
	require.NoError(t, proto.Unmarshal(wireBytes, unknownReq))
	_, err = ValidateIncoming(ctx, unknownReq, "blue")
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Nil / non-positive target_sid rejected with InvalidArgument.
	_, err = ValidateIncoming(ctx, nil, "blue")
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = ValidateIncoming(ctx, &intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 0}, "blue")
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = ValidateIncoming(ctx, &intrav1.ReadCrossServerSelfProfileRequest{TargetSid: -7}, "blue")
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Missing metadata or probe header rejected with PermissionDenied.
	_, err = ValidateIncoming(t.Context(), req, "blue")
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	probeMD := grpcmd.Pairs(
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, "17",
		xcontext.CtxOID, "17",
		xcontext.CtxSID, "1",
		xcontext.CtxColor, "blue",
		xcontext.CtxReferer, "janus.gate.interface",
		probeHeader, "probe",
	)
	_, err = ValidateIncoming(grpcmd.NewIncomingContext(t.Context(), probeMD), req, "blue")
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	// Same-server request rejected with PermissionDenied.
	_, err = ValidateIncoming(validGateIncomingCtx(t, "17", "17", "7", "blue", "janus.gate.interface"), req, "blue")
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	// Malformed or spoofed metadata cases.
	badMDs := map[string]grpcmd.MD{
		"status_svc":    grpcmd.Pairs(xcontext.CtxStatus, "3", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate"),
		"status_admin":  grpcmd.Pairs(xcontext.CtxStatus, "4", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate"),
		"status_dup":    grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate"),
		"status_noncan": grpcmd.Pairs(xcontext.CtxStatus, "01", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate"),
		"uid_oid_diff":  grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "18", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate"),
		"uid_dup":       grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate"),
		"uid_leading_0": grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "017", xcontext.CtxOID, "017", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate"),
		"sid_dup":       grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate"),
		"sid_zero":      grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "0", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate"),
		"color_wrong":   grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "red", xcontext.CtxReferer, "gate"),
		"color_dup":     grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate"),
		"referer_empty": grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, ""),
		"referer_dup":   grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate", xcontext.CtxReferer, "gate"),
		"referer_space": grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, " gate"),
		"referer_ctrl":  grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxReferer, "gate\n1"),
		"gateref_dup":   grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxGateReferer, "a", xcontext.CtxGateReferer, "b"),
		"gateref_empty": grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxGateReferer, ""),
		"gateref_ctrl":  grpcmd.Pairs(xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "1", xcontext.CtxColor, "blue", xcontext.CtxGateReferer, "gate\n1"),
	}
	for name, md := range badMDs {
		_, err = ValidateIncoming(grpcmd.NewIncomingContext(t.Context(), md), req, "blue")
		require.Equal(t, codes.PermissionDenied, status.Code(err), name)
	}

	// Mismatch between raw gRPC metadata and Kratos server metadata is rejected.
	skewed := kratosmd.NewServerContext(ctx, kratosmd.New(map[string][]string{
		xcontext.CtxStatus:  {"1"},
		xcontext.CtxUID:     {"17"},
		xcontext.CtxOID:     {"17"},
		xcontext.CtxSID:     {"2"},
		xcontext.CtxColor:   {"blue"},
		xcontext.CtxReferer: {"janus.gate.interface"},
	}))
	_, err = ValidateIncoming(skewed, req, "blue")
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	// Empty global color fails closed when expectedColor is omitted.
	if profile.Color() == "" {
		_, err = ValidateIncoming(ctx, req, "")
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	}
}
