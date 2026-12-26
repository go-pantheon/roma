package admission

import (
	"errors"
	"os"
)

// SchemaMode is independent of the configuration sources. Only the Player
// binary supports initialization, and only for an explicitly selected job.
func SchemaMode(player bool) (bool, error) {
	mode, set := os.LookupEnv("PANTHEON_SCHEMA_MODE")
	if !set || mode == "verify" {
		return false, nil
	}
	if player && mode == "init" {
		return true, nil
	}
	return false, errors.New("unsupported schema mode")
}
