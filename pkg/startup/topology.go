package startup

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// TopologySchema identifies the unified sanitized Go Pantheon topology contract.
	TopologySchema = "pantheon.topology/v1"
	// ConfigBundleSchema mirrors deploy/config_bundle.py:BUNDLE_SCHEMA.
	ConfigBundleSchema = "pantheon.config-bundle/v1"

	// EnvGuildV2 mirrors janus guild.GuildV2EnabledEnv ("unset" or "1" enables v2; "0" disables).
	EnvGuildV2 = "PANTHEON_GUILD_V2"
	// EnvBroadcastGates mirrors downlink.BroadcastGatesEnv.
	EnvBroadcastGates = "PANTHEON_BROADCAST_GATES"
	// EnvBroadcastDiscovery mirrors downlink.BroadcastDiscoveryEnv.
	EnvBroadcastDiscovery = "PANTHEON_BROADCAST_DISCOVERY"
	// EnvBroadcastMaxGates configures bounded broadcaster gate fanout capacity.
	EnvBroadcastMaxGates = "PANTHEON_BROADCAST_MAX_GATES"
	// EnvTimers mirrors the persistent player timers enable switch.
	EnvTimers = "PANTHEON_TIMERS"

	// DefaultBroadcastMaxGates mirrors downlink.MaxGates default capacity.
	DefaultBroadcastMaxGates = 16
	// HardMaxBroadcastGates mirrors downlink.HardMaxGates upper bound.
	HardMaxBroadcastGates = 256
	// DefaultTimersTable matches roma/pkg/timers.TableName qualified with schema.
	DefaultTimersTable = "public.player_timers"

	// TopologyModeSingleSID represents single-logical-server mode.
	TopologyModeSingleSID = "single-sid"
	// TopologyModeMultiSID represents multi-logical-server mode.
	TopologyModeMultiSID = "multi-sid"

	// BroadcastModeDiscovery discovers Janus gates dynamically via etcd.
	BroadcastModeDiscovery = "discovery"
	// BroadcastModeStatic targets an explicit canonical IPv4:port gate list.
	BroadcastModeStatic = "static"
	// BroadcastModeRedis keeps deprecated legacy Redis broadcast compatibility.
	BroadcastModeRedis = "redis"
)

var (
	// ErrInvalidTopology indicates a malformed or inconsistent topology contract.
	ErrInvalidTopology = errors.New("invalid topology contract")
	// ErrSecretLeak indicates unredacted secret material in a topology or bundle document.
	ErrSecretLeak = errors.New("unredacted secret material detected")

	profilePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	colorPattern   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

	validRoles = map[string]struct{}{
		"account":     {},
		"notice":      {},
		"room":        {},
		"player":      {},
		"broadcaster": {},
		"gate":        {},
		"settle":      {},
	}
	validTransports = map[string]struct{}{
		"tcp": {},
		"ws":  {},
		"kcp": {},
	}
	sensitiveEnvSubstrings = []string{"PASSWORD", "SECRET", "PRIVATE_KEY", "TOKEN_KEY", "SESSION_KEY", "PLATFORM_KEY"}
	rawHexSecretPattern    = regexp.MustCompile(`^[0-9a-fA-F]{32,}$`)
)

// TopologySpec describes a sanitized, validated multi-service Go Pantheon topology.
type TopologySpec struct {
	Schema     string            `json:"schema"`
	Profile    string            `json:"profile"`
	Color      string            `json:"color"`
	Zone       uint32            `json:"zone,omitempty"`
	Mode       string            `json:"mode"`
	SIDs       []int64           `json:"sids"`
	Transports []string          `json:"transports"`
	Features   TopologyFeatures  `json:"features"`
	Broadcast  BroadcastTopology `json:"broadcast"`
	Payment    PaymentTopology   `json:"payment"`
	Timers     TimersTopology    `json:"timers"`
	Services   []ServiceTopology `json:"services"`
}

// TopologyFeatures groups cross-service feature switches.
type TopologyFeatures struct {
	GuildEnabled    bool `json:"guild_enabled"`
	GuildV2Enabled  bool `json:"guild_v2_enabled"`
	PaymentDelivery bool `json:"payment_delivery"`
	TimersEnabled   bool `json:"timers_enabled"`
}

// BroadcastTopology describes Broadcaster-to-Gate downlink delivery configuration.
type BroadcastTopology struct {
	Mode        string   `json:"mode"`
	MaxGates    int      `json:"max_gates"`
	StaticGates []string `json:"static_gates,omitempty"`
}

// PaymentTopology describes automatic payment delivery pairing constraints.
type PaymentTopology struct {
	Enabled            bool   `json:"enabled"`
	SettlementScope    string `json:"settlement_scope,omitempty"`
	HistoricalBackfill bool   `json:"historical_backfill"`
}

// TimersTopology describes persistent player timer store configuration.
type TimersTopology struct {
	Enabled bool   `json:"enabled"`
	Store   string `json:"store,omitempty"`
	Table   string `json:"table,omitempty"`
	Scope   string `json:"scope,omitempty"`
}

// ServiceTopology describes one logical service slot with secret references only.
type ServiceTopology struct {
	Name       string            `json:"name"`
	Role       string            `json:"role"`
	SID        int64             `json:"sid,omitempty"`
	Host       string            `json:"host"`
	Ports      map[string]uint16 `json:"ports"`
	Env        map[string]string `json:"env,omitempty"`
	SecretRefs []string          `json:"secret_refs,omitempty"`
}

// TopologyOptions configures DefaultTopology generation.
type TopologyOptions struct {
	Profile           string
	Color             string
	Zone              uint32
	SIDs              []int64
	GateCount         int
	Transports        []string
	GuildEnabled      bool
	GuildV2Enabled    bool
	PaymentDelivery   bool
	TimersEnabled     bool
	BroadcastMode     string
	BroadcastMaxGates int
	BaseHost          string
	BasePort          uint16
}

// SettlementScope computes base64url(profile)/base64url(color)/base64url(db)
// matching roma/pkg/settlement.DeliveryScope exactly without importing settlement.
func SettlementScope(profile, color, database string) (string, error) {
	if !profilePattern.MatchString(profile) || !colorPattern.MatchString(color) || strings.TrimSpace(database) == "" {
		return "", fmt.Errorf("%w: invalid settlement scope inputs", ErrInvalidTopology)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(profile)) + "/" + enc([]byte(color)) + "/" + enc([]byte(database)), nil
}

// DefaultTopology deterministically generates and validates a sanitized TopologySpec.
func DefaultTopology(opts TopologyOptions) (*TopologySpec, error) { //nolint:gocognit,gocyclo // deterministic single-pass topology builder
	if opts.Profile == "" {
		opts.Profile = "DEV"
	}
	if opts.Color == "" {
		opts.Color = "local"
	}
	if len(opts.SIDs) == 0 {
		opts.SIDs = []int64{DefaultServerID}
	}
	if len(opts.Transports) == 0 {
		opts.Transports = []string{"tcp", "ws", "kcp"}
	}
	if opts.BroadcastMode == "" {
		opts.BroadcastMode = BroadcastModeDiscovery
	}
	if opts.BroadcastMaxGates <= 0 {
		opts.BroadcastMaxGates = DefaultBroadcastMaxGates
	}
	if opts.BaseHost == "" {
		opts.BaseHost = "127.0.0.1"
	}
	if opts.BasePort == 0 {
		opts.BasePort = 18000
	}
	if opts.GateCount <= 0 {
		opts.GateCount = len(opts.SIDs)
	}
	if opts.GuildV2Enabled && !opts.GuildEnabled {
		return nil, fmt.Errorf("%w: guild_v2 requires guild_enabled", ErrInvalidTopology)
	}
	if opts.PaymentDelivery && !opts.TimersEnabled {
		opts.TimersEnabled = true
	}

	multiSID := len(opts.SIDs) > 1
	mode := TopologyModeSingleSID
	if multiSID {
		mode = TopologyModeMultiSID
	}
	if multiSID && opts.PaymentDelivery {
		return nil, fmt.Errorf("%w: automatic payment delivery is disabled in multi-SID mode", ErrMultiSIDForbidden)
	}

	scope := ""
	if opts.PaymentDelivery || opts.TimersEnabled {
		var err error
		scope, err = SettlementScope(opts.Profile, opts.Color, PrimaryDatabase)
		if err != nil {
			return nil, err
		}
	}

	portSeq := int(opts.BasePort)
	nextPort := func() (uint16, error) {
		if portSeq <= 0 || portSeq > 65535 {
			return 0, fmt.Errorf("%w: port allocation exhausted", ErrInvalidTopology)
		}
		p := uint16(portSeq)
		portSeq++
		return p, nil
	}

	allocPorts := func(keys ...string) (map[string]uint16, error) {
		m := make(map[string]uint16, len(keys))
		for _, k := range keys {
			p, err := nextPort()
			if err != nil {
				return nil, err
			}
			m[k] = p
		}
		return m, nil
	}

	services := make([]ServiceTopology, 0, 4+len(opts.SIDs)*2+opts.GateCount)

	accPorts, err := allocPorts("health", "http", "grpc")
	if err != nil {
		return nil, err
	}
	services = append(services, ServiceTopology{
		Name:       "account",
		Role:       "account",
		Host:       opts.BaseHost,
		Ports:      accPorts,
		Env:        map[string]string{"PANTHEON_SCHEMA_MODE": "verify"},
		SecretRefs: []string{"account_config", "account_key", "session_key", "platform_key"},
	})

	noticePorts, err := allocPorts("health", "http", "grpc")
	if err != nil {
		return nil, err
	}
	services = append(services, ServiceTopology{
		Name:       "notice",
		Role:       "notice",
		Host:       opts.BaseHost,
		Ports:      noticePorts,
		Env:        map[string]string{"PANTHEON_SCHEMA_MODE": "verify"},
		SecretRefs: []string{"notice_config"},
	})

	guildVal := boolFlag(opts.GuildEnabled)
	guildV2Val := boolFlag(opts.GuildV2Enabled)
	deliveryVal := boolFlag(opts.PaymentDelivery)
	timersVal := boolFlag(opts.TimersEnabled)

	for _, sid := range opts.SIDs {
		nameSuffix := ""
		if multiSID {
			nameSuffix = fmt.Sprintf("-s%d", sid)
		}
		playerPorts, err := allocPorts("health", "http", "grpc")
		if err != nil {
			return nil, err
		}
		playerEnv := map[string]string{
			EnvServerID:            strconv.FormatInt(sid, 10),
			EnvPaymentDelivery:     deliveryVal,
			EnvTimers:              timersVal,
			"PANTHEON_SCHEMA_MODE": "verify",
		}
		if multiSID {
			playerEnv[EnvMultiSID] = "1"
		}
		services = append(services, ServiceTopology{
			Name:       "player" + nameSuffix,
			Role:       "player",
			SID:        sid,
			Host:       opts.BaseHost,
			Ports:      playerPorts,
			Env:        playerEnv,
			SecretRefs: []string{"player_config", "user_uuid", "spaces_uuid"},
		})

		roomPorts, err := allocPorts("health", "http", "grpc")
		if err != nil {
			return nil, err
		}
		roomEnv := map[string]string{
			EnvServerID:            strconv.FormatInt(sid, 10),
			EnvGuild:               guildVal,
			"PANTHEON_SCHEMA_MODE": "verify",
		}
		if opts.GuildEnabled {
			roomEnv[EnvGuildV2] = guildV2Val
		}
		if multiSID {
			roomEnv[EnvMultiSID] = "1"
		}
		roomRefs := []string{"room_config", "user_uuid", "spaces_uuid"}
		if opts.GuildEnabled {
			roomRefs = append(roomRefs, "guild_mongo_source", "guild_uuid")
		}
		services = append(services, ServiceTopology{
			Name:       "room" + nameSuffix,
			Role:       "room",
			SID:        sid,
			Host:       opts.BaseHost,
			Ports:      roomPorts,
			Env:        roomEnv,
			SecretRefs: roomRefs,
		})
	}

	var gateAddrs []string
	for i := 0; i < opts.GateCount; i++ {
		sid := opts.SIDs[i%len(opts.SIDs)]
		gatePortKeys := append([]string{"health", "http", "grpc"}, opts.Transports...)
		gatePorts, err := allocPorts(gatePortKeys...)
		if err != nil {
			return nil, err
		}
		gateName := fmt.Sprintf("gate-%d", i+1)
		gateEnv := map[string]string{
			EnvServerID:            strconv.FormatInt(sid, 10),
			EnvGuild:               guildVal,
			"PANTHEON_SCHEMA_MODE": "verify",
		}
		if opts.GuildEnabled {
			gateEnv[EnvGuildV2] = guildV2Val
		}
		if multiSID {
			gateEnv[EnvMultiSID] = "1"
		}
		services = append(services, ServiceTopology{
			Name:       gateName,
			Role:       "gate",
			SID:        sid,
			Host:       opts.BaseHost,
			Ports:      gatePorts,
			Env:        gateEnv,
			SecretRefs: []string{"gate_config", "tls_cert"},
		})
		gateAddrs = append(gateAddrs, fmt.Sprintf("%s:%d", opts.BaseHost, gatePorts["grpc"]))
	}

	bcastPorts, err := allocPorts("health", "http", "grpc")
	if err != nil {
		return nil, err
	}
	bcastEnv := map[string]string{
		"PANTHEON_SCHEMA_MODE": "verify",
		EnvBroadcastMaxGates:   strconv.Itoa(opts.BroadcastMaxGates),
	}
	var staticGates []string
	switch opts.BroadcastMode {
	case BroadcastModeDiscovery:
		bcastEnv[EnvBroadcastDiscovery] = "1"
	case BroadcastModeStatic:
		staticGates = slices.Clone(gateAddrs)
		bcastEnv[EnvBroadcastGates] = strings.Join(staticGates, ",")
	case BroadcastModeRedis:
		// Legacy mode leaves both discovery and static envs unset.
	default:
		return nil, fmt.Errorf("%w: unsupported broadcast mode %q", ErrInvalidTopology, opts.BroadcastMode)
	}
	services = append(services, ServiceTopology{
		Name:       "broadcaster",
		Role:       "broadcaster",
		Host:       opts.BaseHost,
		Ports:      bcastPorts,
		Env:        bcastEnv,
		SecretRefs: []string{"broadcaster_config"},
	})

	settlePorts, err := allocPorts("health")
	if err != nil {
		return nil, err
	}
	settleEnv := map[string]string{
		EnvPaymentDelivery: deliveryVal,
		EnvTimers:          timersVal,
	}
	if scope != "" {
		settleEnv["PANTHEON_SETTLEMENT_SCOPE"] = scope
	}
	services = append(services, ServiceTopology{
		Name:       "settle",
		Role:       "settle",
		Host:       opts.BaseHost,
		Ports:      settlePorts,
		Env:        settleEnv,
		SecretRefs: []string{"settle_config"},
	})

	spec := &TopologySpec{
		Schema:     TopologySchema,
		Profile:    opts.Profile,
		Color:      opts.Color,
		Zone:       opts.Zone,
		Mode:       mode,
		SIDs:       slices.Clone(opts.SIDs),
		Transports: slices.Clone(opts.Transports),
		Features: TopologyFeatures{
			GuildEnabled:    opts.GuildEnabled,
			GuildV2Enabled:  opts.GuildV2Enabled,
			PaymentDelivery: opts.PaymentDelivery,
			TimersEnabled:   opts.TimersEnabled,
		},
		Broadcast: BroadcastTopology{
			Mode:        opts.BroadcastMode,
			MaxGates:    opts.BroadcastMaxGates,
			StaticGates: staticGates,
		},
		Payment: PaymentTopology{
			Enabled:            opts.PaymentDelivery,
			SettlementScope:    scope,
			HistoricalBackfill: false,
		},
		Timers: TimersTopology{
			Enabled: opts.TimersEnabled,
			Store:   "postgres",
			Table:   DefaultTimersTable,
			Scope:   scope,
		},
		Services: services,
	}
	if !opts.PaymentDelivery {
		spec.Payment.SettlementScope = ""
	}
	if !opts.TimersEnabled {
		spec.Timers.Store = ""
		spec.Timers.Table = ""
		spec.Timers.Scope = ""
	}
	if err := ValidateTopology(spec); err != nil {
		return nil, err
	}
	return spec, nil
}

// ValidateTopology checks structural validity, port uniqueness, cross-side feature
// parity, multi-SID constraints, broadcast settings, and secret redaction.
func ValidateTopology(spec *TopologySpec) error { //nolint:gocognit,gocyclo // comprehensive single-pass topology validator
	if spec == nil {
		return fmt.Errorf("%w: nil topology spec", ErrInvalidTopology)
	}
	if spec.Schema != TopologySchema {
		return fmt.Errorf("%w: unsupported schema %q", ErrInvalidTopology, spec.Schema)
	}
	if !profilePattern.MatchString(spec.Profile) {
		return fmt.Errorf("%w: invalid profile %q", ErrInvalidTopology, spec.Profile)
	}
	if !colorPattern.MatchString(spec.Color) {
		return fmt.Errorf("%w: invalid color %q", ErrInvalidTopology, spec.Color)
	}
	if len(spec.SIDs) == 0 {
		return fmt.Errorf("%w: at least one sid is required", ErrInvalidTopology)
	}
	sidSet := make(map[int64]struct{}, len(spec.SIDs))
	for _, sid := range spec.SIDs {
		if sid <= 0 {
			return fmt.Errorf("%w: sid must be positive", ErrInvalidTopology)
		}
		if _, dup := sidSet[sid]; dup {
			return fmt.Errorf("%w: duplicate sid %d", ErrInvalidTopology, sid)
		}
		sidSet[sid] = struct{}{}
	}
	multiSID := spec.Mode == TopologyModeMultiSID
	if spec.Mode != TopologyModeSingleSID && spec.Mode != TopologyModeMultiSID {
		return fmt.Errorf("%w: invalid mode %q", ErrInvalidTopology, spec.Mode)
	}
	if multiSID && len(spec.SIDs) < 2 {
		return fmt.Errorf("%w: multi-sid mode requires at least two sids", ErrInvalidTopology)
	}
	if !multiSID && len(spec.SIDs) != 1 {
		return fmt.Errorf("%w: single-sid mode requires exactly one sid", ErrInvalidTopology)
	}
	if len(spec.Transports) == 0 {
		return fmt.Errorf("%w: at least one transport is required", ErrInvalidTopology)
	}
	transportSet := make(map[string]struct{}, len(spec.Transports))
	for _, tr := range spec.Transports {
		if _, ok := validTransports[tr]; !ok {
			return fmt.Errorf("%w: unsupported transport %q", ErrInvalidTopology, tr)
		}
		if _, dup := transportSet[tr]; dup {
			return fmt.Errorf("%w: duplicate transport %q", ErrInvalidTopology, tr)
		}
		transportSet[tr] = struct{}{}
	}
	if spec.Features.GuildV2Enabled && !spec.Features.GuildEnabled {
		return fmt.Errorf("%w: guild_v2 requires guild_enabled", ErrInvalidTopology)
	}
	if multiSID && (spec.Features.PaymentDelivery || spec.Payment.Enabled) {
		return fmt.Errorf("%w: automatic payment delivery is disabled in multi-SID mode", ErrMultiSIDForbidden)
	}
	if spec.Features.PaymentDelivery != spec.Payment.Enabled {
		return fmt.Errorf("%w: features.payment_delivery and payment.enabled mismatch", ErrInvalidTopology)
	}
	if spec.Payment.HistoricalBackfill {
		return fmt.Errorf("%w: historical payment backfill is forbidden", ErrInvalidTopology)
	}
	if spec.Features.TimersEnabled != spec.Timers.Enabled {
		return fmt.Errorf("%w: features.timers_enabled and timers.enabled mismatch", ErrInvalidTopology)
	}
	if spec.Payment.Enabled {
		if strings.TrimSpace(spec.Payment.SettlementScope) == "" {
			return fmt.Errorf("%w: payment.settlement_scope is required when payment delivery is enabled", ErrInvalidTopology)
		}
		if !spec.Timers.Enabled {
			return fmt.Errorf("%w: timers must be enabled when payment delivery is enabled", ErrInvalidTopology)
		}
		if spec.Timers.Scope != spec.Payment.SettlementScope {
			return fmt.Errorf("%w: timers.scope must match payment.settlement_scope", ErrInvalidTopology)
		}
		if spec.Timers.Table != DefaultTimersTable {
			return fmt.Errorf("%w: timers.table must be %s", ErrInvalidTopology, DefaultTimersTable)
		}
	}
	if spec.Broadcast.MaxGates <= 0 {
		return fmt.Errorf("%w: broadcast.max_gates must be positive", ErrInvalidTopology)
	}
	if len(spec.Services) == 0 {
		return fmt.Errorf("%w: services must not be empty", ErrInvalidTopology)
	}

	seenNames := make(map[string]struct{}, len(spec.Services))
	seenAddrPorts := make(map[netip.AddrPort]string, len(spec.Services)*3)
	gateGRPCAddrs := make(map[string]struct{})
	playerSIDs := make(map[int64]int)
	roomSIDs := make(map[int64]int)
	gateSIDs := make(map[int64]int)
	var broadcasters []ServiceTopology
	var players []ServiceTopology
	var rooms []ServiceTopology
	var gates []ServiceTopology
	var settles []ServiceTopology

	for _, svc := range spec.Services {
		if strings.TrimSpace(svc.Name) == "" {
			return fmt.Errorf("%w: empty service name", ErrInvalidTopology)
		}
		if _, dup := seenNames[svc.Name]; dup {
			return fmt.Errorf("%w: duplicate service name %q", ErrInvalidTopology, svc.Name)
		}
		seenNames[svc.Name] = struct{}{}
		if _, ok := validRoles[svc.Role]; !ok {
			return fmt.Errorf("%w: unsupported role %q for %s", ErrInvalidTopology, svc.Role, svc.Name)
		}
		ip, err := netip.ParseAddr(svc.Host)
		if err != nil || !ip.Is4() || ip.Zone() != "" || (!ip.IsLoopback() && !ip.IsPrivate()) {
			return fmt.Errorf("%w: service %s host %q must be IPv4 loopback or private", ErrInvalidTopology, svc.Name, svc.Host)
		}
		if len(svc.Ports) == 0 {
			return fmt.Errorf("%w: service %s must declare at least one port", ErrInvalidTopology, svc.Name)
		}
		for portName, port := range svc.Ports {
			if port == 0 {
				return fmt.Errorf("%w: service %s port %q must be in 1..65535", ErrInvalidTopology, svc.Name, portName)
			}
			ap := netip.AddrPortFrom(ip, port)
			if owner, dup := seenAddrPorts[ap]; dup {
				return fmt.Errorf("%w: address %s collides between %s and %s", ErrInvalidTopology, ap, owner, svc.Name)
			}
			seenAddrPorts[ap] = svc.Name
		}
		if err := validateServiceEnvSecrets(svc.Name, svc.Env); err != nil {
			return err
		}
		switch svc.Role {
		case "player":
			players = append(players, svc)
			playerSIDs[svc.SID]++
		case "room":
			rooms = append(rooms, svc)
			roomSIDs[svc.SID]++
		case "gate":
			gates = append(gates, svc)
			gateSIDs[svc.SID]++
			if gp, ok := svc.Ports["grpc"]; ok {
				gateGRPCAddrs[fmt.Sprintf("%s:%d", svc.Host, gp)] = struct{}{}
			}
		case "broadcaster":
			broadcasters = append(broadcasters, svc)
		case "settle":
			settles = append(settles, svc)
		}
	}

	if err := validateSIDCoverage(sidSet, multiSID, players, rooms, gates, playerSIDs, roomSIDs, gateSIDs); err != nil {
		return err
	}
	if err := validateGuildParity(spec.Features, rooms, gates); err != nil {
		return err
	}
	if err := validatePaymentParity(spec.Payment, players, settles); err != nil {
		return err
	}
	if err := validateBroadcastTopology(spec.Broadcast, broadcasters, gateGRPCAddrs); err != nil {
		return err
	}
	return nil
}

func validateSIDCoverage(
	sidSet map[int64]struct{},
	multiSID bool,
	players, rooms, gates []ServiceTopology,
	playerSIDs, roomSIDs, gateSIDs map[int64]int,
) error {
	for sid := range sidSet {
		if playerSIDs[sid] == 0 {
			return fmt.Errorf("%w: missing player service for sid %d", ErrInvalidTopology, sid)
		}
		if roomSIDs[sid] == 0 {
			return fmt.Errorf("%w: missing room service for sid %d", ErrInvalidTopology, sid)
		}
		if gateSIDs[sid] == 0 {
			return fmt.Errorf("%w: missing gate service for sid %d", ErrInvalidTopology, sid)
		}
	}
	check := func(list []ServiceTopology) error {
		for _, svc := range list {
			if _, ok := sidSet[svc.SID]; !ok {
				return fmt.Errorf("%w: service %s references undeclared sid %d", ErrInvalidTopology, svc.Name, svc.SID)
			}
			envSID, hasEnvSID := svc.Env[EnvServerID]
			if hasEnvSID && envSID != strconv.FormatInt(svc.SID, 10) {
				return fmt.Errorf("%w: service %s %s=%q disagrees with sid %d", ErrInvalidTopology, svc.Name, EnvServerID, envSID, svc.SID)
			}
			mVal, hasMulti := svc.Env[EnvMultiSID]
			if multiSID {
				if !hasMulti || mVal != "1" {
					return fmt.Errorf("%w: service %s must set %s=1 in multi-sid mode", ErrInvalidTopology, svc.Name, EnvMultiSID)
				}
			} else if hasMulti {
				return fmt.Errorf("%w: service %s must not set %s in single-sid mode", ErrInvalidTopology, svc.Name, EnvMultiSID)
			}
		}
		return nil
	}
	for _, list := range [][]ServiceTopology{players, rooms, gates} {
		if err := check(list); err != nil {
			return err
		}
	}
	return nil
}

func validateGuildParity(features TopologyFeatures, rooms, gates []ServiceTopology) error {
	checkOne := func(svc ServiceTopology) error {
		g, err := parseStrictBool01(svc.Env, EnvGuild, false)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidTopology, svc.Name, err)
		}
		if g != features.GuildEnabled {
			return fmt.Errorf("%w: cross-side %s mismatch on %s (got %v, want %v)", ErrInvalidTopology, EnvGuild, svc.Name, g, features.GuildEnabled)
		}
		v2, err := parseStrictBool01(svc.Env, EnvGuildV2, true)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidTopology, svc.Name, err)
		}
		if !features.GuildEnabled {
			if raw, ok := svc.Env[EnvGuildV2]; ok && raw == "1" {
				return fmt.Errorf("%w: %s sets %s=1 while %s is disabled", ErrInvalidTopology, svc.Name, EnvGuildV2, EnvGuild)
			}
			return nil
		}
		if v2 != features.GuildV2Enabled {
			return fmt.Errorf("%w: cross-side %s mismatch on %s (got %v, want %v)", ErrInvalidTopology, EnvGuildV2, svc.Name, v2, features.GuildV2Enabled)
		}
		if svc.Role == "room" {
			if !slices.Contains(svc.SecretRefs, "guild_mongo_source") || !slices.Contains(svc.SecretRefs, "guild_uuid") {
				return fmt.Errorf("%w: room %s must declare guild_mongo_source and guild_uuid secret_refs", ErrInvalidTopology, svc.Name)
			}
		}
		return nil
	}
	for _, svc := range rooms {
		if err := checkOne(svc); err != nil {
			return err
		}
	}
	for _, svc := range gates {
		if err := checkOne(svc); err != nil {
			return err
		}
	}
	return nil
}

func validatePaymentParity(payment PaymentTopology, players, settles []ServiceTopology) error {
	if !payment.Enabled {
		for _, svc := range append(slices.Clone(players), settles...) {
			enabled, err := parseStrictBool01(svc.Env, EnvPaymentDelivery, false)
			if err != nil {
				return fmt.Errorf("%w: %s: %w", ErrInvalidTopology, svc.Name, err)
			}
			if enabled {
				return fmt.Errorf("%w: %s enables %s while payment.enabled is false", ErrInvalidTopology, svc.Name, EnvPaymentDelivery)
			}
		}
		return nil
	}
	if len(settles) == 0 {
		return fmt.Errorf("%w: settle service is required when payment delivery is enabled", ErrInvalidTopology)
	}
	for _, svc := range players {
		enabled, err := parseStrictBool01(svc.Env, EnvPaymentDelivery, false)
		if err != nil || !enabled {
			return fmt.Errorf("%w: player %s must set %s=1", ErrInvalidTopology, svc.Name, EnvPaymentDelivery)
		}
	}
	for _, svc := range settles {
		enabled, err := parseStrictBool01(svc.Env, EnvPaymentDelivery, false)
		if err != nil || !enabled {
			return fmt.Errorf("%w: settle %s must set %s=1", ErrInvalidTopology, svc.Name, EnvPaymentDelivery)
		}
		if scope := svc.Env["PANTHEON_SETTLEMENT_SCOPE"]; scope != payment.SettlementScope {
			return fmt.Errorf("%w: settle %s settlement scope mismatch", ErrInvalidTopology, svc.Name)
		}
	}
	return nil
}

func validateBroadcastTopology(bcast BroadcastTopology, broadcasters []ServiceTopology, gateGRPCAddrs map[string]struct{}) error { //nolint:gocognit // explicit per-mode validation matrix
	if bcast.Mode != BroadcastModeDiscovery && bcast.Mode != BroadcastModeStatic && bcast.Mode != BroadcastModeRedis {
		return fmt.Errorf("%w: unsupported broadcast mode %q", ErrInvalidTopology, bcast.Mode)
	}
	if len(broadcasters) == 0 {
		return fmt.Errorf("%w: broadcaster service is required", ErrInvalidTopology)
	}
	for _, bc := range broadcasters {
		discRaw, hasDisc := bc.Env[EnvBroadcastDiscovery]
		gatesRaw, hasGates := bc.Env[EnvBroadcastGates]
		if hasDisc && discRaw != "1" {
			return fmt.Errorf("%w: %s %s must be unset or 1", ErrInvalidTopology, bc.Name, EnvBroadcastDiscovery)
		}
		if hasDisc && hasGates {
			return fmt.Errorf("%w: %s cannot set both %s and %s", ErrInvalidTopology, bc.Name, EnvBroadcastDiscovery, EnvBroadcastGates)
		}
		switch bcast.Mode {
		case BroadcastModeDiscovery:
			if !hasDisc || hasGates {
				return fmt.Errorf("%w: broadcaster %s must set %s=1 only in discovery mode", ErrInvalidTopology, bc.Name, EnvBroadcastDiscovery)
			}
		case BroadcastModeStatic:
			if !hasGates || hasDisc {
				return fmt.Errorf("%w: broadcaster %s must set %s only in static mode", ErrInvalidTopology, bc.Name, EnvBroadcastGates)
			}
			parsed, err := parseCanonicalGateList(gatesRaw, bcast.MaxGates)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrInvalidTopology, err)
			}
			for _, addr := range parsed {
				if _, ok := gateGRPCAddrs[addr]; !ok {
					return fmt.Errorf("%w: static gate target %q does not match any declared gate grpc endpoint", ErrInvalidTopology, addr)
				}
			}
			if len(bcast.StaticGates) > 0 && !slices.Equal(parsed, bcast.StaticGates) {
				return fmt.Errorf("%w: broadcast.static_gates disagrees with %s env", ErrInvalidTopology, EnvBroadcastGates)
			}
		case BroadcastModeRedis:
			if hasDisc || hasGates {
				return fmt.Errorf("%w: broadcaster %s must leave discovery/static envs unset in redis mode", ErrInvalidTopology, bc.Name)
			}
		}
	}
	return nil
}

func validateServiceEnvSecrets(serviceName string, env map[string]string) error {
	for _, k := range slices.Sorted(maps.Keys(env)) {
		v := env[k]
		if hasSecretMaterial(k, v) {
			return fmt.Errorf("%w: service %s env %s contains unredacted secret material", ErrSecretLeak, serviceName, k)
		}
	}
	return nil
}

func hasSecretMaterial(key, val string) bool {
	if strings.Contains(val, "-----BEGIN ") {
		return true
	}
	if hasUnredactedURICredentials(val) {
		return true
	}
	upperKey := strings.ToUpper(key)
	for _, marker := range sensitiveEnvSubstrings {
		if strings.Contains(upperKey, marker) && val != "" && !strings.HasPrefix(val, "<REDACTED") {
			if rawHexSecretPattern.MatchString(val) || len(val) >= 16 {
				return true
			}
		}
	}
	return false
}

func hasUnredactedURICredentials(raw string) bool {
	idx := strings.Index(raw, "://")
	if idx < 0 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return false
	}
	pw, hasPW := u.User.Password()
	if !hasPW || pw == "" {
		return false
	}
	return !strings.HasPrefix(pw, "<REDACTED")
}

// ValidateRedacted scans raw JSON bytes for PEM blocks, unredacted DSN passwords,
// or any explicit forbidden secret substring.
func ValidateRedacted(raw []byte, forbiddenSecrets []string) error {
	text := string(raw)
	if strings.Contains(text, "-----BEGIN ") {
		return fmt.Errorf("%w: PEM block detected", ErrSecretLeak)
	}
	for _, secret := range forbiddenSecrets {
		if secret != "" && strings.Contains(text, secret) {
			return fmt.Errorf("%w: forbidden secret value detected", ErrSecretLeak)
		}
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("%w: invalid json: %w", ErrInvalidTopology, err)
	}
	return scanJSONForSecrets(doc)
}

func scanJSONForSecrets(v any) error {
	switch cur := v.(type) {
	case string:
		if strings.Contains(cur, "-----BEGIN ") || hasUnredactedURICredentials(cur) {
			return fmt.Errorf("%w: unredacted credential detected in json value", ErrSecretLeak)
		}
	case []any:
		for _, item := range cur {
			if err := scanJSONForSecrets(item); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(cur)) {
			val := cur[key]
			if s, ok := val.(string); ok && hasSecretMaterial(key, s) {
				return fmt.Errorf("%w: unredacted secret in field %q", ErrSecretLeak, key)
			}
			if err := scanJSONForSecrets(val); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateConfigBundleJSON validates deploy/config_bundle.py (--mode default|extended)
// JSON output directly in Go, enforcing redaction and cross-side feature parity.
func ValidateConfigBundleJSON(raw []byte) error {
	if err := ValidateRedacted(raw, nil); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var bundle map[string]any
	if err := dec.Decode(&bundle); err != nil {
		return fmt.Errorf("%w: decode bundle json: %w", ErrInvalidTopology, err)
	}
	schema, _ := bundle["schema"].(string)
	if schema != ConfigBundleSchema {
		return fmt.Errorf("%w: unsupported bundle schema %q", ErrInvalidTopology, schema)
	}
	mode, _ := bundle["mode"].(string)
	switch mode {
	case "default":
		return validateDefaultBundle(bundle)
	case "extended":
		return validateExtendedBundle(bundle)
	default:
		return fmt.Errorf("%w: unsupported bundle mode %q", ErrInvalidTopology, mode)
	}
}

func validateDefaultBundle(bundle map[string]any) error {
	resources, ok := bundle["resources"].([]any)
	if !ok || len(resources) == 0 {
		return fmt.Errorf("%w: default bundle requires non-empty resources list", ErrInvalidTopology)
	}
	var secrets, deployments, services int
	for _, item := range resources {
		doc, ok := item.(map[string]any)
		if !ok {
			return fmt.Errorf("%w: default bundle resource entry must be an object", ErrInvalidTopology)
		}
		kind, _ := doc["kind"].(string)
		switch kind {
		case "Secret":
			secrets++
		case "Deployment":
			deployments++
		case "Service":
			services++
		}
	}
	if secrets == 0 || deployments == 0 || services == 0 {
		return fmt.Errorf("%w: default bundle must contain Secret, Deployment, and Service resources", ErrInvalidTopology)
	}
	return nil
}

func validateExtendedBundle(bundle map[string]any) error { //nolint:gocognit,gocyclo // validates full extended bundle contract in one pass
	servicesRaw, ok := bundle["services"].(map[string]any)
	if !ok || len(servicesRaw) == 0 {
		return fmt.Errorf("%w: extended bundle requires non-empty services map", ErrInvalidTopology)
	}
	staticEnvByService := make(map[string]map[string]string, len(servicesRaw))
	roleByService := make(map[string]string, len(servicesRaw))
	for _, svcName := range slices.Sorted(maps.Keys(servicesRaw)) {
		svcObj, ok := servicesRaw[svcName].(map[string]any)
		if !ok {
			return fmt.Errorf("%w: service %s must be an object", ErrInvalidTopology, svcName)
		}
		role, _ := svcObj["role"].(string)
		if _, valid := validRoles[role]; !valid {
			return fmt.Errorf("%w: service %s has unsupported role %q", ErrInvalidTopology, svcName, role)
		}
		roleByService[svcName] = role

		portsRaw, ok := svcObj["ports"].(map[string]any)
		if !ok || len(portsRaw) == 0 {
			return fmt.Errorf("%w: service %s must declare ports", ErrInvalidTopology, svcName)
		}
		seenPorts := make(map[int]struct{}, len(portsRaw))
		for portName, pv := range portsRaw {
			pf, ok := pv.(float64)
			port := int(pf)
			if !ok || float64(port) != pf || port < 1 || port > 65535 {
				return fmt.Errorf("%w: service %s port %s out of range", ErrInvalidTopology, svcName, portName)
			}
			if _, dup := seenPorts[port]; dup {
				return fmt.Errorf("%w: service %s has duplicate port %d", ErrInvalidTopology, svcName, port)
			}
			seenPorts[port] = struct{}{}
		}

		envMap := make(map[string]string)
		if envList, ok := svcObj["env"].([]any); ok {
			for _, eRaw := range envList {
				eObj, ok := eRaw.(map[string]any)
				if !ok {
					continue
				}
				name, _ := eObj["name"].(string)
				if val, hasVal := eObj["value"].(string); hasVal && name != "" {
					if hasSecretMaterial(name, val) {
						return fmt.Errorf("%w: service %s env %s leaks secret material", ErrSecretLeak, svcName, name)
					}
					envMap[name] = val
				}
			}
		}
		staticEnvByService[svcName] = envMap

		if role == "broadcaster" {
			discRaw, hasDisc := envMap[EnvBroadcastDiscovery]
			gatesRaw, hasGates := envMap[EnvBroadcastGates]
			maxGates, err := parseBroadcastMaxGates(envMap)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrInvalidTopology, err)
			}
			if hasDisc && hasGates {
				return fmt.Errorf("%w: %s cannot set both %s and %s", ErrInvalidTopology, svcName, EnvBroadcastDiscovery, EnvBroadcastGates)
			}
			if hasDisc && discRaw != "1" {
				return fmt.Errorf("%w: %s %s must be 1", ErrInvalidTopology, svcName, EnvBroadcastDiscovery)
			}
			if hasGates {
				if _, err := parseCanonicalGateList(gatesRaw, maxGates); err != nil {
					return fmt.Errorf("%w: %w", ErrInvalidTopology, err)
				}
			}
		}
	}

	// Cross-side PANTHEON_GUILD parity across all room and gate services.
	var guildExpected *bool
	for _, svcName := range slices.Sorted(maps.Keys(roleByService)) {
		role := roleByService[svcName]
		if role != "room" && role != "gate" {
			continue
		}
		enabled, err := parseStrictBool01(staticEnvByService[svcName], EnvGuild, false)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidTopology, svcName, err)
		}
		if guildExpected == nil {
			v := enabled
			guildExpected = &v
		} else if *guildExpected != enabled {
			return fmt.Errorf("%w: cross-side %s mismatch on %s", ErrInvalidTopology, EnvGuild, svcName)
		}
	}

	// Payment delivery parity between player and auxiliary.settle.{worker,purchase}.
	if playerEnv, ok := staticEnvByService["player"]; ok {
		playerEnabled, err := parseStrictBool01(playerEnv, EnvPaymentDelivery, false)
		if err != nil {
			return fmt.Errorf("%w: player: %w", ErrInvalidTopology, err)
		}
		if playerEnabled {
			aux, _ := bundle["auxiliary"].(map[string]any)
			settle, _ := aux["settle"].(map[string]any)
			topScope, _ := settle["settlement_scope"].(string)
			if topScope == "" {
				return fmt.Errorf("%w: auxiliary.settle.settlement_scope is required", ErrInvalidTopology)
			}
			for _, sub := range []string{"worker", "purchase"} {
				subObj, ok := settle[sub].(map[string]any)
				if !ok {
					return fmt.Errorf("%w: auxiliary.settle.%s missing", ErrInvalidTopology, sub)
				}
				subEnv := extractStaticEnvList(subObj["env"])
				subEnabled, err := parseStrictBool01(subEnv, EnvPaymentDelivery, false)
				if err != nil || !subEnabled {
					return fmt.Errorf("%w: auxiliary.settle.%s must set %s=1", ErrInvalidTopology, sub, EnvPaymentDelivery)
				}
			}
			purchase, _ := settle["purchase"].(map[string]any)
			if purchaseScope, _ := purchase["settlement_scope"].(string); purchaseScope != topScope {
				return fmt.Errorf("%w: auxiliary.settle.purchase.settlement_scope mismatch", ErrInvalidTopology)
			}
		}
	}
	return nil
}

func extractStaticEnvList(raw any) map[string]string {
	out := make(map[string]string)
	items, ok := raw.([]any)
	if !ok {
		return out
	}
	for _, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := obj["name"].(string)
		val, hasVal := obj["value"].(string)
		if name != "" && hasVal {
			out[name] = val
		}
	}
	return out
}

func parseStrictBool01(env map[string]string, key string, defaultWhenUnset bool) (bool, error) {
	raw, ok := env[key]
	if !ok {
		return defaultWhenUnset, nil
	}
	switch raw {
	case "1":
		return true, nil
	case "0":
		return false, nil
	default:
		return false, fmt.Errorf("invalid %s=%q", key, raw)
	}
}

func parseBroadcastMaxGates(env map[string]string) (int, error) {
	raw, ok := env[EnvBroadcastMaxGates]
	if !ok {
		return DefaultBroadcastMaxGates, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > HardMaxBroadcastGates || strconv.Itoa(n) != raw {
		return 0, fmt.Errorf("invalid %s=%q", EnvBroadcastMaxGates, raw)
	}
	return n, nil
}

func parseCanonicalGateList(raw string, maxGates int) ([]string, error) {
	if raw == "" {
		return nil, fmt.Errorf("empty %s", EnvBroadcastGates)
	}
	parts := strings.Split(raw, ",")
	if len(parts) > maxGates {
		return nil, fmt.Errorf("%s exceeds max %d gates", EnvBroadcastGates, maxGates)
	}
	seen := make(map[netip.AddrPort]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || strings.TrimSpace(p) != p {
			return nil, fmt.Errorf("malformed gate endpoint %q", p)
		}
		ap, err := netip.ParseAddrPort(p)
		if err != nil || !ap.Addr().Is4() || ap.Addr().Zone() != "" || ap.Port() == 0 || ap.String() != p {
			return nil, fmt.Errorf("gate endpoint %q must be canonical IPv4:port", p)
		}
		if _, dup := seen[ap]; dup {
			return nil, fmt.Errorf("duplicate gate endpoint %q", p)
		}
		seen[ap] = struct{}{}
		out = append(out, p)
	}
	return out, nil
}

func boolFlag(v bool) string {
	if v {
		return "1"
	}
	return "0"
}
