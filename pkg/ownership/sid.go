package ownership

import (
	"context"
	"errors"

	kratosmd "github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/pkg/startup"
	"google.golang.org/grpc/metadata"
)

var (
	// ErrInvalidSID indicates missing, duplicated, or non-canonical SID metadata.
	ErrInvalidSID = errors.New("invalid server id metadata")
	// ErrWrongServer indicates a cross-server request or player document SID mismatch.
	ErrWrongServer = errors.New("ownership wrong server")
)

// ParseIncomingSID validates that raw gRPC incoming metadata contains exactly
// one canonical positive base-10 int64 value for xcontext.CtxSID.
func ParseIncomingSID(ctx context.Context) (int64, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return 0, ErrInvalidSID
	}
	return parseSingleCanonicalSID(md.Get(xcontext.CtxSID))
}

// ParseContextSID validates SID metadata on ctx for internal callers.
// When raw gRPC incoming metadata is present it must carry a single canonical
// positive SID; when Kratos server metadata is present it must also carry a
// single canonical positive SID, and both must agree if both are present.
func ParseContextSID(ctx context.Context) (int64, error) {
	var (
		hasGRPC   bool
		grpcSID   int64
		hasServer bool
		serverSID int64
	)
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		hasGRPC = true
		sid, err := parseSingleCanonicalSID(md.Get(xcontext.CtxSID))
		if err != nil {
			return 0, err
		}
		grpcSID = sid
	}
	if smd, ok := kratosmd.FromServerContext(ctx); ok {
		hasServer = true
		sid, err := parseSingleCanonicalSID(smd.Values(xcontext.CtxSID))
		if err != nil {
			return 0, err
		}
		serverSID = sid
	}
	switch {
	case hasGRPC && hasServer:
		if grpcSID != serverSID {
			return 0, ErrInvalidSID
		}
		return grpcSID, nil
	case hasGRPC:
		return grpcSID, nil
	case hasServer:
		return serverSID, nil
	default:
		return 0, ErrInvalidSID
	}
}

func parseSingleCanonicalSID(vals []string) (int64, error) {
	if len(vals) != 1 {
		return 0, ErrInvalidSID
	}
	sid, err := startup.ParseCanonicalPositiveSID(vals[0])
	if err != nil {
		return 0, ErrInvalidSID
	}
	return sid, nil
}
