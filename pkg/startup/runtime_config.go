package startup

import (
	"errors"
	"fmt"
	"os"
)

const (
	// EnvPaymentDelivery mirrors settlement.DeliveryEnv without introducing a
	// package dependency from pkg/startup to pkg/settlement.
	EnvPaymentDelivery = "PANTHEON_PAYMENT_DELIVERY"
	// EnvGuild mirrors guild.EnvEnabled without introducing a package dependency
	// from pkg/startup to app/room/internal/guild.
	EnvGuild = "PANTHEON_GUILD"
)

var (
	// ErrInvalidPaymentDelivery indicates an invalid PANTHEON_PAYMENT_DELIVERY value.
	ErrInvalidPaymentDelivery = errors.New("invalid PANTHEON_PAYMENT_DELIVERY")
	// ErrInvalidGuild indicates an invalid PANTHEON_GUILD value.
	ErrInvalidGuild = errors.New("invalid PANTHEON_GUILD")
)

// RuntimeConfig consolidates the process-level startup flags shared across Roma
// services so callers validate topology and feature toggles consistently.
type RuntimeConfig struct {
	Storage         StorageTarget
	PaymentDelivery bool
	GuildEnabled    bool
}

// ResolveRuntimeConfig resolves and validates process-level startup flags using
// lookup (defaulting to os.LookupEnv).
func ResolveRuntimeConfig(lookup func(string) (string, bool)) (RuntimeConfig, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	target, err := ResolveStorageTarget(lookup)
	if err != nil {
		return RuntimeConfig{}, err
	}
	delivery, err := resolveBoolFlag(lookup, EnvPaymentDelivery, ErrInvalidPaymentDelivery)
	if err != nil {
		return RuntimeConfig{}, err
	}
	guild, err := resolveBoolFlag(lookup, EnvGuild, ErrInvalidGuild)
	if err != nil {
		return RuntimeConfig{}, err
	}
	if target.MultiSID && delivery {
		return RuntimeConfig{}, fmt.Errorf("%w: automatic payment delivery is disabled in multi-SID mode", ErrMultiSIDForbidden)
	}
	return RuntimeConfig{
		Storage:         target,
		PaymentDelivery: delivery,
		GuildEnabled:    guild,
	}, nil
}

// LoadRuntimeConfigFromEnv resolves RuntimeConfig from the process environment.
func LoadRuntimeConfigFromEnv() (RuntimeConfig, error) {
	return ResolveRuntimeConfig(os.LookupEnv)
}

func resolveBoolFlag(lookup func(string) (string, bool), key string, sentinel error) (bool, error) {
	raw, ok := lookup(key)
	if !ok || raw == "0" {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, fmt.Errorf("%w: must be unset, 0, or 1", sentinel)
}
