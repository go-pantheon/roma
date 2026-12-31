package downlink

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestParseGates(t *testing.T) {
	t.Parallel()

	got, err := ParseGates("127.0.0.1:9001")
	require.NoError(t, err)
	require.Equal(t, []string{"127.0.0.1:9001"}, got)

	got, err = ParseGates("10.0.0.2:9002,10.0.0.1:9001")
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.2:9002", "10.0.0.1:9001"}, got)

	sixteen := make([]string, 0, MaxGates)
	for i := 1; i <= MaxGates; i++ {
		sixteen = append(sixteen, fmt.Sprintf("10.0.0.%d:9001", i))
	}
	got, err = ParseGates(strings.Join(sixteen, ","))
	require.NoError(t, err)
	require.Equal(t, sixteen, got)

	seventeen := append(append([]string(nil), sixteen...), "10.0.0.17:9001")
	for _, bad := range []string{
		"",
		" ",
		"\t",
		" 127.0.0.1:9001",
		"127.0.0.1:9001 ",
		"127.0.0.1:9001,",
		",127.0.0.1:9001",
		"127.0.0.1:9001,,127.0.0.1:9002",
		"127.0.0.1:9001,127.0.0.1:9001",
		"127.0.0.1:0",
		"127.0.0.1:65536",
		"127.0.0.1",
		"localhost:9001",
		"http://127.0.0.1:9001",
		"[::1]:9001",
		"[::ffff:127.0.0.1]:9001",
		"0.0.0.0:9001",
		"224.0.0.1:9001",
		"169.254.1.1:9001",
		"127.0.0.01:9001",
		strings.Join(seventeen, ","),
	} {
		_, err := ParseGates(bad)
		require.Errorf(t, err, "expected ParseGates(%q) to fail", bad)
	}
}

//nolint:paralleltest // modifies process environment via t.Setenv.
func TestLoadGatesFromEnv(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		require.NoError(t, unsetEnvForTest(t, BroadcastGatesEnv))
		gates, err := LoadGatesFromEnv()
		require.NoError(t, err)
		require.Nil(t, gates)
	})
	t.Run("explicit empty rejected", func(t *testing.T) {
		t.Setenv(BroadcastGatesEnv, "")
		_, err := LoadGatesFromEnv()
		require.Error(t, err)
	})
	t.Run("explicit whitespace rejected", func(t *testing.T) {
		t.Setenv(BroadcastGatesEnv, "   ")
		_, err := LoadGatesFromEnv()
		require.Error(t, err)
	})
	t.Run("valid", func(t *testing.T) {
		t.Setenv(BroadcastGatesEnv, "127.0.0.1:9001,127.0.0.1:9002")
		gates, err := LoadGatesFromEnv()
		require.NoError(t, err)
		require.Equal(t, []string{"127.0.0.1:9001", "127.0.0.1:9002"}, gates)
	})
}

func unsetEnvForTest(t *testing.T, key string) error {
	t.Helper()
	t.Setenv(key, "")
	return os.Unsetenv(key)
}

func TestResolveBroadcastDiscoveryAndConfig(t *testing.T) {
	t.Parallel()

	lookupOf := func(m map[string]string) func(string) (string, bool) {
		return func(key string) (string, bool) {
			v, ok := m[key]
			return v, ok
		}
	}

	enabled, err := ResolveBroadcastDiscovery(lookupOf(nil))
	require.NoError(t, err)
	require.False(t, enabled)

	enabled, err = ResolveBroadcastDiscovery(lookupOf(map[string]string{BroadcastDiscoveryEnv: "1"}))
	require.NoError(t, err)
	require.True(t, enabled)

	for _, bad := range []string{"", " ", "0", "true", "false", " 1", "1 ", "01", "2"} {
		_, err := ResolveBroadcastDiscovery(lookupOf(map[string]string{BroadcastDiscoveryEnv: bad}))
		require.Errorf(t, err, "expected ResolveBroadcastDiscovery(%q) to fail", bad)
	}

	cfg, err := ResolveBroadcastConfig(lookupOf(nil))
	require.NoError(t, err)
	require.Equal(t, BroadcastModeRedis, cfg.Mode)
	require.Nil(t, cfg.Gates)

	cfg, err = ResolveBroadcastConfig(lookupOf(map[string]string{BroadcastDiscoveryEnv: "1"}))
	require.NoError(t, err)
	require.Equal(t, BroadcastModeDiscovery, cfg.Mode)
	require.Nil(t, cfg.Gates)

	cfg, err = ResolveBroadcastConfig(lookupOf(map[string]string{BroadcastGatesEnv: "10.0.0.1:9001,10.0.0.2:9002"}))
	require.NoError(t, err)
	require.Equal(t, BroadcastModeStatic, cfg.Mode)
	require.Equal(t, []string{"10.0.0.1:9001", "10.0.0.2:9002"}, cfg.Gates)

	for _, badEnv := range []map[string]string{
		{BroadcastDiscoveryEnv: ""},
		{BroadcastDiscoveryEnv: "0"},
		{BroadcastDiscoveryEnv: "true"},
		{BroadcastDiscoveryEnv: "1", BroadcastGatesEnv: "127.0.0.1:9001"},
		{BroadcastDiscoveryEnv: "1", BroadcastGatesEnv: ""},
		{BroadcastDiscoveryEnv: "0", BroadcastGatesEnv: "127.0.0.1:9001"},
		{BroadcastGatesEnv: ""},
		{BroadcastMaxGatesEnv: "0"},
		{BroadcastMaxGatesEnv: "257"},
		{BroadcastMaxGatesEnv: "abc"},
		{BroadcastDisableRedisEnv: "1"},
		{BroadcastDisableRedisEnv: "true"},
	} {
		_, err := ResolveBroadcastConfig(lookupOf(badEnv))
		require.Errorf(t, err, "expected ResolveBroadcastConfig(%v) to fail", badEnv)
	}

	// Configurable MaxGates > 16 works for both static parsing and report parsing.
	twenty := make([]string, 0, 20)
	for i := 1; i <= 20; i++ {
		twenty = append(twenty, fmt.Sprintf("10.0.2.%d:9001", i))
	}
	cfg20, err := ResolveBroadcastConfig(lookupOf(map[string]string{
		BroadcastMaxGatesEnv: "24",
		BroadcastGatesEnv:    strings.Join(twenty, ","),
	}))
	require.NoError(t, err)
	require.Equal(t, 24, cfg20.MaxGates)
	require.Len(t, cfg20.Gates, 20)

	statuses := make([]string, 20)
	for i := range statuses {
		statuses[i] = string(StatusQueued)
	}
	rep20, err := ParseReportWithLimit(metadata.Pairs(TrailerGates, "20", TrailerResults, strings.Join(statuses, ",")), nil, 24)
	require.NoError(t, err)
	require.Len(t, rep20.Results, 20)
	require.True(t, rep20.AllAccepted())
}

//nolint:paralleltest // modifies process environment via t.Setenv.
func TestLoadBroadcastConfigFromEnv(t *testing.T) {
	t.Run("redis default when both unset", func(t *testing.T) {
		require.NoError(t, unsetEnvForTest(t, BroadcastDiscoveryEnv))
		require.NoError(t, unsetEnvForTest(t, BroadcastGatesEnv))
		cfg, err := LoadBroadcastConfigFromEnv()
		require.NoError(t, err)
		require.Equal(t, BroadcastModeRedis, cfg.Mode)
	})
	t.Run("discovery enabled", func(t *testing.T) {
		require.NoError(t, unsetEnvForTest(t, BroadcastGatesEnv))
		t.Setenv(BroadcastDiscoveryEnv, "1")
		cfg, err := LoadBroadcastConfigFromEnv()
		require.NoError(t, err)
		require.Equal(t, BroadcastModeDiscovery, cfg.Mode)
	})
	t.Run("coexistence rejected", func(t *testing.T) {
		t.Setenv(BroadcastDiscoveryEnv, "1")
		t.Setenv(BroadcastGatesEnv, "127.0.0.1:9001")
		_, err := LoadBroadcastConfigFromEnv()
		require.Error(t, err)
	})
}

func TestValidateAnnouncement(t *testing.T) {
	t.Parallel()

	validBody := func(data []byte) []*v1.PushBody {
		return []*v1.PushBody{{
			Mod:         AnnouncementMod,
			Seq:         AnnouncementSeq,
			Obj:         0,
			DataVersion: 0,
			Data:        data,
		}}
	}

	b, err := ValidateAnnouncement("blue-01", 1, validBody([]byte("公告一")))
	require.NoError(t, err)
	require.Equal(t, []byte("公告一"), b.GetData())

	maxData := []byte(strings.Repeat("a", MaxAnnouncementBytes))
	_, err = ValidateAnnouncement("a"+strings.Repeat("0", 31), 999999999, validBody(maxData))
	require.NoError(t, err)

	for _, color := range []string{"", "Blue", "1blue", "-blue", "blue_1", "blue 1", "a" + strings.Repeat("b", 32)} {
		_, err := ValidateAnnouncement(color, 1, validBody([]byte("ok")))
		require.Errorf(t, err, "color %q should be rejected", color)
	}

	for _, sid := range []int64{0, -1, -999} {
		_, err := ValidateAnnouncement("blue", sid, validBody([]byte("ok")))
		require.Errorf(t, err, "sid %d should be rejected", sid)
	}

	_, err = ValidateAnnouncement("blue", 1, nil)
	require.Error(t, err)
	_, err = ValidateAnnouncement("blue", 1, []*v1.PushBody{nil})
	require.Error(t, err)
	_, err = ValidateAnnouncement("blue", 1, append(validBody([]byte("a")), validBody([]byte("b"))...))
	require.Error(t, err)
	_, err = ValidateAnnouncement("blue", 1, []*v1.PushBody{{Mod: 1, Seq: 1, Data: []byte("private")}})
	require.Error(t, err)
	_, err = ValidateAnnouncement("blue", 1, []*v1.PushBody{{Mod: 7, Seq: 2, Data: []byte("wrong seq")}})
	require.Error(t, err)
	_, err = ValidateAnnouncement("blue", 1, []*v1.PushBody{{Mod: 7, Seq: 1, Obj: 1, Data: []byte("nonzero obj")}})
	require.Error(t, err)
	_, err = ValidateAnnouncement("blue", 1, []*v1.PushBody{{Mod: 7, Seq: 1, DataVersion: 1, Data: []byte("nonzero dv")}})
	require.Error(t, err)

	_, err = ValidateAnnouncement("blue", 1, validBody(nil))
	require.Error(t, err)
	_, err = ValidateAnnouncement("blue", 1, validBody([]byte(strings.Repeat("a", MaxAnnouncementBytes+1))))
	require.Error(t, err)
	_, err = ValidateAnnouncement("blue", 1, validBody([]byte{0xff, 0xfe}))
	require.Error(t, err)
	for _, bad := range []string{"a\nb", "a\rb", "a\tb", "a\x00b", "a\x7fb", "a\u0085b"} {
		_, err := ValidateAnnouncement("blue", 1, validBody([]byte(bad)))
		require.Errorf(t, err, "control char payload %q should be rejected", bad)
	}
}

func TestClassifyGateResult(t *testing.T) {
	t.Parallel()

	permErr := status.Error(codes.PermissionDenied, "denied")
	invalidErr := status.Error(codes.InvalidArgument, "bad")
	unavailErr := status.Error(codes.Unavailable, "down")
	deadlineErr := status.Error(codes.DeadlineExceeded, "timeout")

	for _, tc := range []struct {
		name    string
		pushed  bool
		trailer metadata.MD
		err     error
		want    Status
	}{
		{"queued", true, metadata.Pairs(TrailerQueued, "3", TrailerFailed, "0"), nil, StatusQueued},
		{"empty", false, metadata.Pairs(TrailerQueued, "0", TrailerFailed, "0"), nil, StatusEmpty},
		{"partial", false, metadata.Pairs(TrailerQueued, "2", TrailerFailed, "1"), nil, StatusPartial},
		{"failed", false, metadata.Pairs(TrailerQueued, "0", TrailerFailed, "2"), nil, StatusFailed},
		{"rejected permission denied", false, metadata.Pairs(TrailerRejected, "1"), permErr, StatusRejected},
		{"rejected invalid argument", false, metadata.Pairs(TrailerRejected, "1"), invalidErr, StatusRejected},
		{"unavailable with rejected trailer is unknown", false, metadata.Pairs(TrailerRejected, "1"), unavailErr, StatusUnknown},
		{"permission denied without trailer is unknown", false, nil, permErr, StatusUnknown},
		{"permission denied with queued trailer is unknown", false, metadata.Pairs(TrailerRejected, "1", TrailerQueued, "1"), permErr, StatusUnknown},
		{"deadline exceeded is unknown", false, nil, deadlineErr, StatusUnknown},
		{"ok missing trailers is unknown", true, nil, nil, StatusUnknown},
		{"ok pushed mismatch queued is unknown", false, metadata.Pairs(TrailerQueued, "1", TrailerFailed, "0"), nil, StatusUnknown},
		{"ok pushed mismatch empty is unknown", true, metadata.Pairs(TrailerQueued, "0", TrailerFailed, "0"), nil, StatusUnknown},
		{"ok pushed mismatch partial is unknown", true, metadata.Pairs(TrailerQueued, "1", TrailerFailed, "1"), nil, StatusUnknown},
		{"ok pushed mismatch failed is unknown", true, metadata.Pairs(TrailerQueued, "0", TrailerFailed, "1"), nil, StatusUnknown},
		{"ok with rejected trailer is unknown", true, metadata.Pairs(TrailerQueued, "1", TrailerFailed, "0", TrailerRejected, "1"), nil, StatusUnknown},
		{"ok leading zero is unknown", true, metadata.Pairs(TrailerQueued, "01", TrailerFailed, "0"), nil, StatusUnknown},
		{"ok negative count is unknown", false, metadata.Pairs(TrailerQueued, "-1", TrailerFailed, "0"), nil, StatusUnknown},
		{"ok multi-value trailer is unknown", true, metadata.Pairs(TrailerQueued, "1", TrailerQueued, "2", TrailerFailed, "0"), nil, StatusUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, ClassifyGateResult(tc.pushed, tc.trailer, tc.err))
		})
	}
}

func TestParseReport(t *testing.T) {
	t.Parallel()

	rpcFail := status.Error(codes.Internal, "incomplete")

	r, err := ParseReport((Report{Results: []Status{StatusQueued, StatusEmpty}}).Trailer(), nil)
	require.NoError(t, err)
	require.Equal(t, []Status{StatusQueued, StatusEmpty}, r.Results)

	r, err = ParseReport((Report{Results: []Status{StatusQueued, StatusUnknown}}).Trailer(), rpcFail)
	require.ErrorIs(t, err, rpcFail)
	require.NotErrorIs(t, err, ErrUnavailable)
	require.Equal(t, []Status{StatusQueued, StatusUnknown}, r.Results)

	for _, tc := range []struct {
		name string
		md   metadata.MD
		err  error
	}{
		{"missing trailers ok", nil, nil},
		{"missing trailers err", nil, rpcFail},
		{"false ok with failed gate", metadata.Pairs(TrailerGates, "2", TrailerResults, "queued,failed"), nil},
		{"false err with all accepted", metadata.Pairs(TrailerGates, "2", TrailerResults, "queued,empty"), rpcFail},
		{"count mismatch", metadata.Pairs(TrailerGates, "2", TrailerResults, "queued"), nil},
		{"unknown status token", metadata.Pairs(TrailerGates, "1", TrailerResults, "bogus"), nil},
		{"zero gates", metadata.Pairs(TrailerGates, "0", TrailerResults, ""), nil},
		{"over max gates", metadata.Pairs(TrailerGates, "17", TrailerResults, strings.Repeat("queued,", 16)+"queued"), nil},
		{"leading zero gates", metadata.Pairs(TrailerGates, "01", TrailerResults, "queued"), nil},
		{"duplicate gates header", metadata.Pairs(TrailerGates, "1", TrailerGates, "1", TrailerResults, "queued"), nil},
		{"duplicate results header", metadata.Pairs(TrailerGates, "1", TrailerResults, "queued", TrailerResults, "queued"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseReport(tc.md, tc.err)
			require.ErrorIs(t, err, ErrUnavailable)
			require.Empty(t, got.Results)
			if tc.err != nil {
				require.True(t, errors.Is(err, tc.err))
			}
		})
	}
}

type fakeGateServer struct {
	gatev1.UnimplementedPushServiceServer
	t                 *testing.T
	calls             atomic.Int32
	returnUnavailable atomic.Bool
}

func (s *fakeGateServer) Push(ctx context.Context, req *gatev1.PushRequest) (*gatev1.PushResponse, error) {
	s.calls.Add(1)
	md, ok := metadata.FromIncomingContext(ctx)
	assert.True(s.t, ok)
	assert.Equal(s.t, []string{"blue"}, md.Get(HeaderColor))
	assert.Equal(s.t, []string{"42"}, md.Get(HeaderSID))
	assert.Empty(s.t, md.Get("x-forwarded-for"))

	body := req.GetBody()
	assert.Equal(s.t, AnnouncementMod, body.GetMod())
	assert.Equal(s.t, AnnouncementSeq, body.GetSeq())
	assert.Zero(s.t, body.GetObj())
	assert.Zero(s.t, body.GetDataVersion())
	assert.Equal(s.t, []byte("公告一"), body.GetData())

	if s.returnUnavailable.Load() {
		return nil, status.Error(codes.Unavailable, "transient")
	}
	assert.NoError(s.t, grpc.SetTrailer(ctx, metadata.Pairs(TrailerQueued, "2", TrailerFailed, "0")))
	return &gatev1.PushResponse{Pushed: true}, nil
}

//nolint:paralleltest // verifies proxy env vars are ignored via t.Setenv.
func TestPushGateWireHeadersNoProxyNoRetry(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")

	var lc net.ListenConfig
	lis, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)

	fake := &fakeGateServer{t: t}
	srv := grpc.NewServer()
	gatev1.RegisterPushServiceServer(srv, fake)

	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		require.NoError(t, <-done)
	})

	cc, err := DialGate(lis.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("x-forwarded-for", "192.0.2.9"))

	body := &v1.PushBody{Mod: AnnouncementMod, Seq: AnnouncementSeq, Data: []byte("公告一")}
	require.Equal(t, StatusQueued, PushGate(ctx, cc, "blue", 42, body))
	require.EqualValues(t, 1, fake.calls.Load())

	fake.returnUnavailable.Store(true)
	require.Equal(t, StatusUnknown, PushGate(ctx, cc, "blue", 42, body))
	require.EqualValues(t, 2, fake.calls.Load())
}
