// Package crossprofile provides read-only cross-server self profile lookup,
// directional source allowlist parsing, and strict Gate unary metadata checks.
package crossprofile

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/go-pantheon/roma/pkg/startup"
)

const (
	// EnvProfileSources configures the comma-separated canonical positive
	// source logical server IDs allowed to invoke cross-server self profile
	// reads against this Player service. Disabled when unset; setting it in
	// single-server mode (without PANTHEON_MULTI_SID=1) is rejected at startup.
	EnvProfileSources = "PANTHEON_PROFILE_SOURCES"
)

var (
	// ErrInvalidProfileSources indicates malformed, duplicate, self, or
	// disallowed PANTHEON_PROFILE_SOURCES configuration.
	ErrInvalidProfileSources = errors.New("invalid PANTHEON_PROFILE_SOURCES")
	// ErrProfileSourcesRequiresMultiSID indicates PANTHEON_PROFILE_SOURCES was
	// configured while PANTHEON_MULTI_SID=1 is not enabled.
	ErrProfileSourcesRequiresMultiSID = fmt.Errorf("%w: requires %s=1", ErrInvalidProfileSources, startup.EnvMultiSID)
)

// ProfileSources holds the validated directional source SID allowlist for one
// Player service instance.
type ProfileSources struct {
	localSID startup.ServerID
	multiSID bool
	allowed  map[int64]struct{}
}

// ProfileSourcesFromEnv resolves PANTHEON_PROFILE_SOURCES from the process
// environment for localSID and multiSID mode.
func ProfileSourcesFromEnv(localSID startup.ServerID, multiSID bool) (ProfileSources, error) {
	return ResolveProfileSources(os.LookupEnv, localSID, multiSID)
}

// ResolveProfileSources resolves PANTHEON_PROFILE_SOURCES using lookup
// (defaulting to os.LookupEnv). Unset defaults to disabled in both single-server
// and multi-SID modes. Explicitly setting PANTHEON_PROFILE_SOURCES when
// multiSID is false is rejected fail-closed.
func ResolveProfileSources(lookup func(string) (string, bool), localSID startup.ServerID, multiSID bool) (ProfileSources, error) {
	if !localSID.Valid() {
		return ProfileSources{}, startup.ErrInvalidServerID
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	raw, set := lookup(EnvProfileSources)
	if !set {
		return ProfileSources{localSID: localSID, multiSID: multiSID}, nil
	}
	if !multiSID {
		return ProfileSources{}, ErrProfileSourcesRequiresMultiSID
	}
	return ParseProfileSources(raw, localSID)
}

// ParseProfileSources parses a non-empty comma-separated list of unique
// canonical positive source SIDs that do not include localSID.
func ParseProfileSources(raw string, localSID startup.ServerID) (ProfileSources, error) {
	if !localSID.Valid() {
		return ProfileSources{}, startup.ErrInvalidServerID
	}
	if raw == "" {
		return ProfileSources{}, fmt.Errorf("%w: empty value", ErrInvalidProfileSources)
	}
	parts := strings.Split(raw, ",")
	allowed := make(map[int64]struct{}, len(parts))
	local := localSID.Int64()
	for _, part := range parts {
		src, err := startup.ParseCanonicalPositiveSID(part)
		if err != nil {
			return ProfileSources{}, fmt.Errorf("%w: %w", ErrInvalidProfileSources, err)
		}
		if src == local {
			return ProfileSources{}, fmt.Errorf("%w: source sid equals local sid", ErrInvalidProfileSources)
		}
		if _, dup := allowed[src]; dup {
			return ProfileSources{}, fmt.Errorf("%w: duplicate source sid", ErrInvalidProfileSources)
		}
		allowed[src] = struct{}{}
	}
	return ProfileSources{
		localSID: localSID,
		multiSID: true,
		allowed:  allowed,
	}, nil
}

// NewProfileSources constructs a validated ProfileSources programmatically.
func NewProfileSources(localSID startup.ServerID, multiSID bool, sources []int64) (ProfileSources, error) {
	if !localSID.Valid() {
		return ProfileSources{}, startup.ErrInvalidServerID
	}
	if !multiSID {
		if len(sources) > 0 {
			return ProfileSources{}, ErrProfileSourcesRequiresMultiSID
		}
		return ProfileSources{localSID: localSID, multiSID: false}, nil
	}
	if len(sources) == 0 {
		return ProfileSources{localSID: localSID, multiSID: true}, nil
	}
	allowed := make(map[int64]struct{}, len(sources))
	local := localSID.Int64()
	for _, src := range sources {
		if src <= 0 {
			return ProfileSources{}, fmt.Errorf("%w: source sid must be positive", ErrInvalidProfileSources)
		}
		if src == local {
			return ProfileSources{}, fmt.Errorf("%w: source sid equals local sid", ErrInvalidProfileSources)
		}
		if _, dup := allowed[src]; dup {
			return ProfileSources{}, fmt.Errorf("%w: duplicate source sid", ErrInvalidProfileSources)
		}
		allowed[src] = struct{}{}
	}
	return ProfileSources{
		localSID: localSID,
		multiSID: true,
		allowed:  allowed,
	}, nil
}

// LocalSID returns the fixed target logical server ID bound to this allowlist.
func (s ProfileSources) LocalSID() startup.ServerID { return s.localSID }

// MultiSID reports whether multi-SID mode was enabled when constructing s.
func (s ProfileSources) MultiSID() bool { return s.multiSID }

// Enabled reports whether at least one cross-server source is enabled in
// multi-SID mode.
func (s ProfileSources) Enabled() bool {
	return s.multiSID && s.localSID.Valid() && len(s.allowed) > 0
}

// Allows reports whether sourceSID is explicitly allowed to issue cross-server
// self profile reads against LocalSID().
func (s ProfileSources) Allows(sourceSID int64) bool {
	if !s.Enabled() || sourceSID <= 0 || sourceSID == s.localSID.Int64() {
		return false
	}
	_, ok := s.allowed[sourceSID]
	return ok
}

// Sources returns a sorted copy of the allowed source SIDs.
func (s ProfileSources) Sources() []int64 {
	if len(s.allowed) == 0 {
		return nil
	}
	out := make([]int64, 0, len(s.allowed))
	for sid := range s.allowed {
		out = append(out, sid)
	}
	slices.Sort(out)
	return out
}
