package crossprofile

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	kratosmd "github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	maxRefererLen = 256
	probeHeader   = "pantheon-probe"
)

var (
	// ErrInvalidRequest indicates a nil request, unknown protobuf fields, or non-positive target_sid.
	ErrInvalidRequest = errors.New("invalid cross-server profile request")
	// ErrInvalidCaller indicates missing, duplicated, non-canonical, or unauthorized Gate metadata.
	ErrInvalidCaller = errors.New("invalid cross-server profile caller")

	gateStatusValue = strconv.FormatInt(int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), 10)
)

// Caller holds validated request and raw incoming Gate metadata for a
// cross-server self profile read.
type Caller struct {
	UID       int64
	SourceSID int64
	TargetSID int64
	Color     string
	Referer   string
}

// ValidateIncoming validates the protobuf request (rejecting nil, unknown wire
// fields, and non-positive target_sid) and raw single-value incoming gRPC Gate
// metadata (required: CtxStatus=ONLINE_STATUS_GATE, canonical positive
// CtxUID==CtxOID, canonical positive CtxSID != target_sid, and CtxColor ==
// expectedColor; optional: CtxReferer and CtxGateReferer are validated only
// when present and are not independent authorization). When expectedColor is
// empty, profile.Color() is used.
func ValidateIncoming(ctx context.Context, req *intrav1.ReadCrossServerSelfProfileRequest, expectedColor string) (Caller, error) {
	if req == nil {
		return Caller{}, status.Error(codes.InvalidArgument, "missing cross-server profile request")
	}
	if len(req.ProtoReflect().GetUnknown()) > 0 {
		return Caller{}, status.Error(codes.InvalidArgument, "unknown fields in cross-server profile request")
	}
	targetSID := req.GetTargetSid()
	if targetSID <= 0 {
		return Caller{}, status.Error(codes.InvalidArgument, "invalid target server id")
	}

	md, ok := grpcmd.FromIncomingContext(ctx)
	if !ok {
		return Caller{}, status.Error(codes.PermissionDenied, "missing gate metadata")
	}
	if len(md.Get(probeHeader)) > 0 {
		return Caller{}, status.Error(codes.PermissionDenied, "probe metadata not allowed")
	}
	smd, hasServerMD := kratosmd.FromServerContext(ctx)

	statusVal, ok := singleMetadataValue(md, smd, hasServerMD, xcontext.CtxStatus)
	if !ok || statusVal != gateStatusValue {
		return Caller{}, status.Error(codes.PermissionDenied, "invalid gate caller status")
	}

	uidRaw, ok := singleMetadataValue(md, smd, hasServerMD, xcontext.CtxUID)
	if !ok {
		return Caller{}, status.Error(codes.PermissionDenied, "invalid gate uid metadata")
	}
	uid, err := startup.ParseCanonicalPositiveSID(uidRaw)
	if err != nil {
		return Caller{}, status.Error(codes.PermissionDenied, "invalid gate uid metadata")
	}

	oidRaw, ok := singleMetadataValue(md, smd, hasServerMD, xcontext.CtxOID)
	if !ok {
		return Caller{}, status.Error(codes.PermissionDenied, "invalid gate oid metadata")
	}
	oid, err := startup.ParseCanonicalPositiveSID(oidRaw)
	if err != nil || oid != uid {
		return Caller{}, status.Error(codes.PermissionDenied, "gate uid and oid mismatch")
	}

	sourceSID, err := ownership.ParseIncomingSID(ctx)
	if err != nil {
		return Caller{}, status.Error(codes.PermissionDenied, "invalid gate source sid metadata")
	}
	if hasServerMD {
		if sidVal, ok := singleMetadataValue(md, smd, true, xcontext.CtxSID); !ok || sidVal != strconv.FormatInt(sourceSID, 10) {
			return Caller{}, status.Error(codes.PermissionDenied, "invalid gate source sid metadata")
		}
	}

	wantColor := expectedColor
	if wantColor == "" {
		wantColor = profile.Color()
	}
	colorVal, ok := singleMetadataValue(md, smd, hasServerMD, xcontext.CtxColor)
	if !ok || wantColor == "" || colorVal != wantColor {
		return Caller{}, status.Error(codes.PermissionDenied, "invalid gate color metadata")
	}

	referer, ok := optionalReferer(md, smd, hasServerMD, xcontext.CtxReferer)
	if !ok {
		return Caller{}, status.Error(codes.PermissionDenied, "invalid gate referer metadata")
	}
	if _, ok := optionalReferer(md, smd, hasServerMD, xcontext.CtxGateReferer); !ok {
		return Caller{}, status.Error(codes.PermissionDenied, "invalid gate referer metadata")
	}

	if sourceSID == targetSID {
		return Caller{}, status.Error(codes.PermissionDenied, "same-server cross-server profile read forbidden")
	}

	return Caller{
		UID:       uid,
		SourceSID: sourceSID,
		TargetSID: targetSID,
		Color:     colorVal,
		Referer:   referer,
	}, nil
}

func optionalReferer(md grpcmd.MD, smd kratosmd.Metadata, hasServerMD bool, key string) (string, bool) {
	if len(md.Get(key)) == 0 && (!hasServerMD || len(smd.Values(key)) == 0) {
		return "", true
	}
	val, ok := singleMetadataValue(md, smd, hasServerMD, key)
	if !ok || !validReferer(val) {
		return "", false
	}
	return val, true
}

func singleMetadataValue(md grpcmd.MD, smd kratosmd.Metadata, hasServerMD bool, key string) (string, bool) {
	rawVals := md.Get(key)
	if len(rawVals) != 1 {
		return "", false
	}
	val := rawVals[0]
	if hasServerMD {
		srvVals := smd.Values(key)
		if len(srvVals) != 1 || srvVals[0] != val {
			return "", false
		}
	}
	return val, true
}

func validReferer(v string) bool {
	if len(v) == 0 || len(v) > maxRefererLen {
		return false
	}
	if strings.TrimSpace(v) != v || !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if r <= 0x1f || r == 0x7f {
			return false
		}
	}
	return true
}
