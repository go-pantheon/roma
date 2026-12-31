// Package downlink implements direct gRPC public announcement fanout from
// Broadcaster to trusted static Janus gate endpoints.
package downlink

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	BroadcastGatesEnv        = "PANTHEON_BROADCAST_GATES"
	BroadcastDiscoveryEnv    = "PANTHEON_BROADCAST_DISCOVERY"
	BroadcastMaxGatesEnv     = "PANTHEON_BROADCAST_MAX_GATES"
	BroadcastDisableRedisEnv = "PANTHEON_BROADCAST_DISABLE_REDIS"

	DefaultMaxGates = 16
	MaxGates        = DefaultMaxGates
	HardMaxGates    = 256

	AnnouncementMod      int32 = int32(climod.ModuleID_Announcement)
	AnnouncementSeq      int32 = int32(cliseq.AnnouncementSeq_PublicNotice)
	MaxAnnouncementBytes       = 1024

	HeaderColor     = "x-pantheon-color"
	HeaderSID       = "x-pantheon-sid"
	TrailerQueued   = "x-pantheon-queued"
	TrailerFailed   = "x-pantheon-failed"
	TrailerRejected = "x-pantheon-rejected"
	TrailerGates    = "x-pantheon-gates"
	TrailerResults  = "x-pantheon-results"
)

// Status describes the per-gate outcome reported for one direct gate broadcast.
type Status string

const (
	StatusQueued   Status = "queued"
	StatusEmpty    Status = "empty"
	StatusPartial  Status = "partial"
	StatusFailed   Status = "failed"
	StatusRejected Status = "rejected"
	StatusUnknown  Status = "unknown"
)

var ErrUnavailable = errors.New("broadcast downlink report unavailable")

// ValidStatus reports whether s is one of the six frozen per-gate statuses.
func ValidStatus(s Status) bool {
	switch s {
	case StatusQueued, StatusEmpty, StatusPartial, StatusFailed, StatusRejected, StatusUnknown:
		return true
	default:
		return false
	}
}

// Report preserves ordered per-gate statuses matching configured gates.
type Report struct {
	Results []Status
}

// AllAccepted reports whether every gate returned queued or empty.
func (r Report) AllAccepted() bool {
	if len(r.Results) == 0 {
		return false
	}
	for _, s := range r.Results {
		if s != StatusQueued && s != StatusEmpty {
			return false
		}
	}
	return true
}

// Trailer encodes the ordered per-gate report into gRPC trailing metadata.
func (r Report) Trailer() metadata.MD {
	parts := make([]string, len(r.Results))
	for i, s := range r.Results {
		parts[i] = string(s)
	}
	return metadata.Pairs(
		TrailerGates, strconv.Itoa(len(r.Results)),
		TrailerResults, strings.Join(parts, ","),
	)
}

// ParseReport strictly validates Broadcaster gRPC trailers and checks that the
// RPC error matches the per-gate statuses. Missing, malformed, or contradictory
// trailers return ErrUnavailable joined with rpcErr without retrying.
func ParseReport(md metadata.MD, rpcErr error) (Report, error) {
	return ParseReportWithLimit(md, rpcErr, MaxGates)
}

// ParseReportWithLimit validates Broadcaster gRPC trailers against an explicit
// gate limit in 1..HardMaxGates.
func ParseReportWithLimit(md metadata.MD, rpcErr error, maxGates int) (Report, error) {
	unavailable := errors.Join(ErrUnavailable, rpcErr)
	if maxGates < 1 || maxGates > HardMaxGates {
		return Report{}, unavailable
	}
	gateVals := md.Get(TrailerGates)
	resultVals := md.Get(TrailerResults)
	if len(gateVals) != 1 || len(resultVals) != 1 {
		return Report{}, unavailable
	}
	gateCount, err := strconv.Atoi(gateVals[0])
	if err != nil || gateCount < 1 || gateCount > maxGates || strconv.Itoa(gateCount) != gateVals[0] {
		return Report{}, unavailable
	}
	parts := strings.Split(resultVals[0], ",")
	if len(parts) != gateCount {
		return Report{}, unavailable
	}
	results := make([]Status, gateCount)
	for i, part := range parts {
		s := Status(part)
		if !ValidStatus(s) {
			return Report{}, unavailable
		}
		results[i] = s
	}
	report := Report{Results: results}
	failed := !report.AllAccepted()
	if failed != (rpcErr != nil) {
		return Report{}, unavailable
	}
	return report, rpcErr
}

// BroadcastMode selects how Broadcaster delivers Broadcast announcements.
type BroadcastMode int

const (
	BroadcastModeRedis BroadcastMode = iota
	BroadcastModeStatic
	BroadcastModeDiscovery
)

// BroadcastConfig holds the validated Broadcaster direct-delivery env settings.
type BroadcastConfig struct {
	Mode     BroadcastMode
	Gates    []string
	MaxGates int
}

// LoadMaxGatesFromEnv reads PANTHEON_BROADCAST_MAX_GATES.
func LoadMaxGatesFromEnv() (int, error) {
	return ResolveMaxGates(os.LookupEnv)
}

// ResolveMaxGates resolves PANTHEON_BROADCAST_MAX_GATES using lookup.
// Unset returns (DefaultMaxGates, nil); explicit values must be canonical
// base-10 integers in 1..HardMaxGates.
func ResolveMaxGates(lookup func(string) (string, bool)) (int, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	raw, ok := lookup(BroadcastMaxGatesEnv)
	if !ok {
		return DefaultMaxGates, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > HardMaxGates || strconv.Itoa(n) != raw {
		return 0, fmt.Errorf("invalid %s: must be canonical integer in 1..%d", BroadcastMaxGatesEnv, HardMaxGates)
	}
	return n, nil
}

func resolveDisableRedis(lookup func(string) (string, bool)) (bool, error) {
	raw, ok := lookup(BroadcastDisableRedisEnv)
	if !ok || raw == "0" {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, fmt.Errorf("invalid %s: must be unset, 0, or 1", BroadcastDisableRedisEnv)
}

// LoadBroadcastDiscoveryFromEnv reads PANTHEON_BROADCAST_DISCOVERY.
// Unset returns (false, nil); only exact "1" returns (true, nil); any other
// explicit value (including "", "0", "true", or whitespace) returns an error.
func LoadBroadcastDiscoveryFromEnv() (bool, error) {
	return ResolveBroadcastDiscovery(os.LookupEnv)
}

// ResolveBroadcastDiscovery resolves PANTHEON_BROADCAST_DISCOVERY using lookup.
func ResolveBroadcastDiscovery(lookup func(string) (string, bool)) (bool, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	raw, ok := lookup(BroadcastDiscoveryEnv)
	if !ok {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, fmt.Errorf("invalid %s: must be unset or 1", BroadcastDiscoveryEnv)
}

// LoadBroadcastConfigFromEnv validates PANTHEON_BROADCAST_GATES and
// PANTHEON_BROADCAST_DISCOVERY together, rejecting coexistence or invalid values.
func LoadBroadcastConfigFromEnv() (BroadcastConfig, error) {
	return ResolveBroadcastConfig(os.LookupEnv)
}

// ResolveBroadcastConfig validates static, discovery, max-gates, and legacy
// Redis deprecation broadcast env variables.
func ResolveBroadcastConfig(lookup func(string) (string, bool)) (BroadcastConfig, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	maxGates, err := ResolveMaxGates(lookup)
	if err != nil {
		return BroadcastConfig{}, err
	}
	disableRedis, err := resolveDisableRedis(lookup)
	if err != nil {
		return BroadcastConfig{}, err
	}
	discovery, err := ResolveBroadcastDiscovery(lookup)
	if err != nil {
		return BroadcastConfig{}, err
	}
	rawGates, hasGates := lookup(BroadcastGatesEnv)
	if hasGates {
		if discovery {
			return BroadcastConfig{}, fmt.Errorf("invalid broadcast config: %s and %s cannot both be set", BroadcastGatesEnv, BroadcastDiscoveryEnv)
		}
		gates, err := ParseGatesWithLimit(rawGates, maxGates)
		if err != nil {
			return BroadcastConfig{}, err
		}
		return BroadcastConfig{Mode: BroadcastModeStatic, Gates: gates, MaxGates: maxGates}, nil
	}
	if discovery {
		return BroadcastConfig{Mode: BroadcastModeDiscovery, MaxGates: maxGates}, nil
	}
	if disableRedis {
		return BroadcastConfig{}, fmt.Errorf("legacy Redis public broadcast is disabled; set %s=1 or %s", BroadcastDiscoveryEnv, BroadcastGatesEnv)
	}
	return BroadcastConfig{Mode: BroadcastModeRedis, MaxGates: maxGates}, nil
}

// LoadGatesFromEnv reads PANTHEON_BROADCAST_GATES.
// When unset, it returns (nil, nil) so callers keep legacy Redis broadcast.
// When set (including empty or whitespace), it strictly validates 1..16 unique IPv4:port targets.
func LoadGatesFromEnv() ([]string, error) {
	raw, ok := os.LookupEnv(BroadcastGatesEnv)
	if !ok {
		return nil, nil
	}
	return ParseGates(raw)
}

// ParseGates parses 1..MaxGates unique trusted static IPv4:port endpoints in fixed order.
func ParseGates(raw string) ([]string, error) {
	return ParseGatesWithLimit(raw, MaxGates)
}

// ParseGatesWithLimit parses 1..maxGates unique trusted static IPv4:port endpoints in fixed order.
func ParseGatesWithLimit(raw string, maxGates int) ([]string, error) {
	if maxGates < 1 || maxGates > HardMaxGates {
		return nil, fmt.Errorf("invalid %s: max gates %d out of range 1..%d", BroadcastMaxGatesEnv, maxGates, HardMaxGates)
	}
	if raw == "" {
		return nil, fmt.Errorf("invalid %s: empty value", BroadcastGatesEnv)
	}
	parts := strings.Split(raw, ",")
	if len(parts) > maxGates {
		return nil, fmt.Errorf("invalid %s: exceeds maximum of %d gates", BroadcastGatesEnv, maxGates)
	}
	seen := make(map[netip.AddrPort]struct{}, len(parts))
	gates := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || strings.TrimSpace(part) != part {
			return nil, fmt.Errorf("invalid %s: malformed gate entry", BroadcastGatesEnv)
		}
		ap, err := netip.ParseAddrPort(part)
		if err != nil {
			return nil, fmt.Errorf("invalid %s: %w", BroadcastGatesEnv, err)
		}
		addr := ap.Addr()
		if !addr.Is4() || addr.Zone() != "" || ap.Port() == 0 || ap.String() != part {
			return nil, fmt.Errorf("invalid %s: endpoint must be canonical IPv4:port", BroadcastGatesEnv)
		}
		if !addr.IsGlobalUnicast() && !addr.IsLoopback() {
			return nil, fmt.Errorf("invalid %s: endpoint address not allowed", BroadcastGatesEnv)
		}
		if _, dup := seen[ap]; dup {
			return nil, fmt.Errorf("invalid %s: duplicate gate endpoint", BroadcastGatesEnv)
		}
		seen[ap] = struct{}{}
		gates = append(gates, part)
	}
	return gates, nil
}

// ValidateColor checks whether color matches ^[a-z][a-z0-9-]{0,31}$.
func ValidateColor(color string) bool {
	if len(color) == 0 || len(color) > 32 {
		return false
	}
	if color[0] < 'a' || color[0] > 'z' {
		return false
	}
	for i := 1; i < len(color); i++ {
		c := color[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// ValidateSID checks whether sid is a positive int64.
func ValidateSID(sid int64) bool {
	return sid > 0
}

// ValidateAnnouncement verifies the frozen public announcement envelope before
// any gate RPC is attempted.
func ValidateAnnouncement(color string, sid int64, bodies []*v1.PushBody) (*v1.PushBody, error) {
	if !ValidateColor(color) {
		return nil, errors.New("invalid broadcast color")
	}
	if !ValidateSID(sid) {
		return nil, errors.New("invalid broadcast sid")
	}
	if len(bodies) != 1 || bodies[0] == nil {
		return nil, errors.New("broadcast requires exactly one announcement body")
	}
	body := bodies[0]
	if body.GetMod() != AnnouncementMod || body.GetSeq() != AnnouncementSeq {
		return nil, errors.New("broadcast body must use public announcement mod/seq")
	}
	if body.GetObj() != 0 || body.GetDataVersion() != 0 {
		return nil, errors.New("broadcast body obj and data_version must be zero")
	}
	data := body.GetData()
	if len(data) == 0 || len(data) > MaxAnnouncementBytes {
		return nil, errors.New("broadcast announcement data length out of range")
	}
	if !utf8.Valid(data) {
		return nil, errors.New("broadcast announcement data must be valid utf-8")
	}
	for _, r := range string(data) {
		if unicode.IsControl(r) {
			return nil, errors.New("broadcast announcement data must not contain control characters")
		}
	}
	return body, nil
}

// ClassifyGateResult maps a single Janus PushService.Push response, trailer,
// and RPC error into one of the six frozen per-gate statuses.
func ClassifyGateResult(pushed bool, trailer metadata.MD, rpcErr error) Status {
	if rpcErr != nil {
		code := status.Code(rpcErr)
		if code != codes.PermissionDenied && code != codes.InvalidArgument {
			return StatusUnknown
		}
		rejected := trailer.Get(TrailerRejected)
		if len(rejected) != 1 || rejected[0] != "1" {
			return StatusUnknown
		}
		if len(trailer.Get(TrailerQueued)) != 0 || len(trailer.Get(TrailerFailed)) != 0 {
			return StatusUnknown
		}
		return StatusRejected
	}

	if len(trailer.Get(TrailerRejected)) != 0 {
		return StatusUnknown
	}
	queued, okQ := parseCanonicalNonNegativeInt(trailer, TrailerQueued)
	failed, okF := parseCanonicalNonNegativeInt(trailer, TrailerFailed)
	if !okQ || !okF {
		return StatusUnknown
	}
	switch {
	case queued > 0 && failed == 0 && pushed:
		return StatusQueued
	case queued == 0 && failed == 0 && !pushed:
		return StatusEmpty
	case queued > 0 && failed > 0 && !pushed:
		return StatusPartial
	case queued == 0 && failed > 0 && !pushed:
		return StatusFailed
	default:
		return StatusUnknown
	}
}

func parseCanonicalNonNegativeInt(md metadata.MD, key string) (int64, bool) {
	vals := md.Get(key)
	if len(vals) != 1 {
		return 0, false
	}
	n, err := strconv.ParseInt(vals[0], 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != vals[0] {
		return 0, false
	}
	return n, true
}
