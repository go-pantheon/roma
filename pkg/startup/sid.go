package startup

import (
	"errors"
	"fmt"
	"os"
	"strconv"
)

const (
	// EnvServerID selects the fixed logical server ID for a service process.
	EnvServerID = "PANTHEON_SID"
	// DefaultServerID is used when PANTHEON_SID is unset.
	DefaultServerID int64 = 1
)

// ErrInvalidServerID indicates an invalid PANTHEON_SID value.
var ErrInvalidServerID = errors.New("invalid PANTHEON_SID")

// ServerID is the startup-fixed canonical positive server identifier.
type ServerID int64

// Int64 returns the underlying int64 value.
func (s ServerID) Int64() int64 { return int64(s) }

// Valid reports whether s is a positive server identifier.
func (s ServerID) Valid() bool { return s > 0 }

// String formats s as canonical base-10 text.
func (s ServerID) String() string { return strconv.FormatInt(int64(s), 10) }

// ParseCanonicalPositiveSID parses raw as a canonical base-10 positive int64
// without signs, leading zeros, or whitespace.
func ParseCanonicalPositiveSID(raw string) (int64, error) {
	if raw == "" {
		return 0, fmt.Errorf("%w: empty", ErrInvalidServerID)
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 || strconv.FormatInt(v, 10) != raw {
		return 0, fmt.Errorf("%w: must be canonical positive int64", ErrInvalidServerID)
	}
	return v, nil
}

// ResolveServerID resolves PANTHEON_SID using lookup (defaulting to os.LookupEnv).
// Unset defaults to DefaultServerID (1); explicitly set values must be a
// canonical positive int64 (including explicit "1").
func ResolveServerID(lookup func(string) (string, bool)) (ServerID, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	raw, ok := lookup(EnvServerID)
	if !ok {
		return ServerID(DefaultServerID), nil
	}
	v, err := ParseCanonicalPositiveSID(raw)
	if err != nil {
		return 0, err
	}
	return ServerID(v), nil
}

// ServerIDFromEnv resolves PANTHEON_SID from the process environment.
func ServerIDFromEnv() (ServerID, error) {
	return ResolveServerID(os.LookupEnv)
}
