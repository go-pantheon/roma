package service

import (
	"context"
	"errors"

	"github.com/go-pantheon/roma/app/player/internal/crossprofile"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// CrossServerProfileService serves read-only cross-server self profile lookups
// directly from committed MongoDB primary snapshots without player activation.
type CrossServerProfileService struct {
	intrav1.UnimplementedCrossServerProfileServiceServer

	reader  crossprofile.Reader
	sources crossprofile.ProfileSources
	color   string
}

// NewCrossServerProfileService constructs the formal CrossServerProfileService
// using profile.Color() as the target color domain.
func NewCrossServerProfileService(
	reader crossprofile.Reader,
	sources crossprofile.ProfileSources,
) (intrav1.CrossServerProfileServiceServer, error) {
	if reader == nil {
		return nil, errors.New("cross-server profile service: nil reader")
	}
	if !sources.LocalSID().Valid() {
		return nil, startup.ErrInvalidServerID
	}
	return &CrossServerProfileService{
		reader:  reader,
		sources: sources,
	}, nil
}

// NewCrossServerProfileServiceWithColor constructs CrossServerProfileService
// with an explicit non-empty expected color domain instead of reading global
// profile.Color().
func NewCrossServerProfileServiceWithColor(
	reader crossprofile.Reader,
	sources crossprofile.ProfileSources,
	color string,
) (intrav1.CrossServerProfileServiceServer, error) {
	if color == "" {
		return nil, errors.New("cross-server profile service: empty color")
	}
	if reader == nil {
		return nil, errors.New("cross-server profile service: nil reader")
	}
	if !sources.LocalSID().Valid() {
		return nil, startup.ErrInvalidServerID
	}
	return &CrossServerProfileService{
		reader:  reader,
		sources: sources,
		color:   color,
	}, nil
}

// ReadCrossServerSelfProfile validates the request, raw single-value Gate
// metadata, target server domain, and directional PANTHEON_PROFILE_SOURCES
// allowlist before reading the player's committed nickname directly from MongoDB.
func (s *CrossServerProfileService) ReadCrossServerSelfProfile(
	ctx context.Context,
	req *intrav1.ReadCrossServerSelfProfileRequest,
) (*intrav1.ReadCrossServerSelfProfileResponse, error) {
	caller, err := crossprofile.ValidateIncoming(ctx, req, s.color)
	if err != nil {
		return nil, err
	}
	localSID := s.sources.LocalSID()
	if !localSID.Valid() || caller.TargetSID != localSID.Int64() {
		return nil, status.Error(codes.PermissionDenied, "target server id mismatch")
	}
	if !s.sources.Allows(caller.SourceSID) {
		return nil, status.Error(codes.PermissionDenied, "cross-server profile source not allowed")
	}
	if s.reader == nil {
		return nil, status.Error(codes.Unavailable, "cross-server profile reader unavailable")
	}

	name, err := s.reader.ReadCommittedName(ctx, caller.UID)
	if err != nil {
		return nil, mapCrossServerReadError(err)
	}
	return &intrav1.ReadCrossServerSelfProfileResponse{
		Sid:  localSID.Int64(),
		Name: name,
	}, nil
}

func mapCrossServerReadError(err error) error {
	switch {
	case errors.Is(err, crossprofile.ErrNotFound):
		return status.Error(codes.NotFound, "player profile not found")
	case errors.Is(err, ownership.ErrWrongServer):
		return status.Error(codes.PermissionDenied, "player profile server mismatch")
	case errors.Is(err, crossprofile.ErrInvalidRequest):
		return status.Error(codes.InvalidArgument, "invalid cross-server profile request")
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "cross-server profile read timed out")
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "cross-server profile read canceled")
	default:
		return status.Error(codes.Unavailable, "cross-server profile unavailable")
	}
}
