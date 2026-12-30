package startup

import (
	"errors"
	"fmt"
	"os"
)

const (
	// EnvMultiSID explicitly enables multi-logical-server mode when set to "1".
	// Unset keeps single-server behavior (including explicit non-1 PANTHEON_SID);
	// any other value is rejected fail-closed.
	EnvMultiSID = "PANTHEON_MULTI_SID"

	// PrimaryDatabase is the MongoDB database used by single-server mode and
	// logical server 1 in multi-SID mode.
	PrimaryDatabase = "pantheon"
	// PrimaryMongoRuntimeUser is the MongoDB runtime user for PrimaryDatabase.
	PrimaryMongoRuntimeUser = "pantheon"
	// PrimaryMongoInitUser is the MongoDB initializer user for PrimaryDatabase.
	PrimaryMongoInitUser = "pantheon_init"
)

var (
	// ErrInvalidMultiSID indicates an invalid PANTHEON_MULTI_SID value.
	ErrInvalidMultiSID = errors.New("invalid PANTHEON_MULTI_SID")
	// ErrMultiSIDForbidden indicates a legacy or unisolated operation that is
	// explicitly disabled when PANTHEON_MULTI_SID=1.
	ErrMultiSIDForbidden = errors.New("operation is forbidden when PANTHEON_MULTI_SID=1")
)

// StorageTarget captures the resolved logical-server storage contract derived
// from PANTHEON_MULTI_SID and PANTHEON_SID.
type StorageTarget struct {
	MultiSID    bool
	SID         ServerID
	Database    string
	RuntimeUser string
	InitUser    string
}

// IsSecondary reports whether this target is an additional logical server
// (PANTHEON_MULTI_SID=1 and SID > 1) whose shared PostgreSQL schema is already
// initialized by SID 1 and whose MongoDB database is isolated per SID.
func (t StorageTarget) IsSecondary() bool {
	return t.MultiSID && t.SID > ServerID(DefaultServerID)
}

// ResolveMultiSID resolves PANTHEON_MULTI_SID using lookup (defaulting to os.LookupEnv).
// Unset returns (false, nil); only exact "1" returns (true, nil); any other
// value (including "", "0", "true", or whitespace) returns ErrInvalidMultiSID.
func ResolveMultiSID(lookup func(string) (string, bool)) (bool, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	raw, ok := lookup(EnvMultiSID)
	if !ok {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, fmt.Errorf("%w: must be unset or 1", ErrInvalidMultiSID)
}

// MultiSIDEnabled reports whether PANTHEON_MULTI_SID=1 is explicitly enabled.
func MultiSIDEnabled() (bool, error) {
	return ResolveMultiSID(os.LookupEnv)
}

// RejectMultiSID returns nil in single-server mode, ErrMultiSIDForbidden when
// PANTHEON_MULTI_SID=1, or ErrInvalidMultiSID if PANTHEON_MULTI_SID is invalid.
func RejectMultiSID() error {
	multiSID, err := MultiSIDEnabled()
	if err != nil {
		return err
	}
	if multiSID {
		return ErrMultiSIDForbidden
	}
	return nil
}

// ExpectedMongoDatabase returns the exact MongoDB database name required for
// (sid, multiSID): single-server mode and SID 1 use "pantheon"; multi-SID
// secondary servers (SID > 1) use "pantheon_s<SID>".
func ExpectedMongoDatabase(sid ServerID, multiSID bool) (string, error) {
	if !sid.Valid() {
		return "", ErrInvalidServerID
	}
	if !multiSID || sid == ServerID(DefaultServerID) {
		return PrimaryDatabase, nil
	}
	return fmt.Sprintf("pantheon_s%d", sid.Int64()), nil
}

// ExpectedMongoRuntimeUser returns the exact MongoDB runtime role required for
// (sid, multiSID): "pantheon" for single-server mode and SID 1, or
// "pantheon_s<SID>" for multi-SID secondary servers.
func ExpectedMongoRuntimeUser(sid ServerID, multiSID bool) (string, error) {
	if !sid.Valid() {
		return "", ErrInvalidServerID
	}
	if !multiSID || sid == ServerID(DefaultServerID) {
		return PrimaryMongoRuntimeUser, nil
	}
	return fmt.Sprintf("pantheon_s%d", sid.Int64()), nil
}

// ExpectedMongoInitUser returns the exact MongoDB initializer role required for
// (sid, multiSID): "pantheon_init" for single-server mode and SID 1, or
// "pantheon_s<SID>_init" for multi-SID secondary servers.
func ExpectedMongoInitUser(sid ServerID, multiSID bool) (string, error) {
	if !sid.Valid() {
		return "", ErrInvalidServerID
	}
	if !multiSID || sid == ServerID(DefaultServerID) {
		return PrimaryMongoInitUser, nil
	}
	return fmt.Sprintf("pantheon_s%d_init", sid.Int64()), nil
}

// ResolveStorageTarget resolves the combined multi-SID and SID storage target
// using lookup (defaulting to os.LookupEnv).
func ResolveStorageTarget(lookup func(string) (string, bool)) (StorageTarget, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	multiSID, err := ResolveMultiSID(lookup)
	if err != nil {
		return StorageTarget{}, err
	}
	sid, err := ResolveServerID(lookup)
	if err != nil {
		return StorageTarget{}, err
	}
	db, err := ExpectedMongoDatabase(sid, multiSID)
	if err != nil {
		return StorageTarget{}, err
	}
	rtUser, err := ExpectedMongoRuntimeUser(sid, multiSID)
	if err != nil {
		return StorageTarget{}, err
	}
	initUser, err := ExpectedMongoInitUser(sid, multiSID)
	if err != nil {
		return StorageTarget{}, err
	}
	return StorageTarget{
		MultiSID:    multiSID,
		SID:         sid,
		Database:    db,
		RuntimeUser: rtUser,
		InitUser:    initUser,
	}, nil
}

// StorageTargetFromEnv resolves the storage target from the process environment.
func StorageTargetFromEnv() (StorageTarget, error) {
	return ResolveStorageTarget(os.LookupEnv)
}
