package main

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/app/player/internal/crossprofile"
	db "github.com/go-pantheon/roma/gen/api/db/player/v1"
	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func multiSIDEnvOf(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := kv[k]
		return v, ok
	}
}

func incomingGateProfileContext(ctx context.Context, sourceSID int64, color string) context.Context {
	md := metadata.Pairs(
		xcontext.CtxStatus, strconv.FormatInt(int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), 10),
		xcontext.CtxUID, strconv.FormatInt(sidDemoUID, 10),
		xcontext.CtxOID, strconv.FormatInt(sidDemoUID, 10),
		xcontext.CtxSID, strconv.FormatInt(sourceSID, 10),
		xcontext.CtxColor, color,
		xcontext.CtxReferer, "janus.gate.service",
	)
	return metadata.NewIncomingContext(ctx, md)
}

func TestResolveMultiSIDConfig(t *testing.T) {
	t.Parallel()

	cfg1, err := resolveMultiSIDConfig(multiSIDEnvOf(map[string]string{
		startup.EnvMultiSID: "1",
		startup.EnvServerID: "1",
	}))
	require.NoError(t, err)
	require.True(t, cfg1.target.MultiSID)
	require.Equal(t, int64(1), cfg1.target.SID.Int64())
	require.Equal(t, startup.PrimaryDatabase, cfg1.target.Database)
	require.False(t, cfg1.sources.Enabled())
	require.False(t, cfg1.sources.Allows(7))
	require.Equal(t, multiSIDDemoNameOne, cfg1.wantName)
	require.False(t, cfg1.expectProfileRead)

	cfgDefault1, err := resolveMultiSIDConfig(multiSIDEnvOf(map[string]string{
		startup.EnvMultiSID: "1",
	}))
	require.NoError(t, err)
	require.Equal(t, int64(1), cfgDefault1.target.SID.Int64())
	require.False(t, cfgDefault1.sources.Enabled())
	require.Equal(t, multiSIDDemoNameOne, cfgDefault1.wantName)
	require.False(t, cfgDefault1.expectProfileRead)

	cfg7, err := resolveMultiSIDConfig(multiSIDEnvOf(map[string]string{
		startup.EnvMultiSID:            "1",
		startup.EnvServerID:            "7",
		crossprofile.EnvProfileSources: "1",
	}))
	require.NoError(t, err)
	require.True(t, cfg7.target.MultiSID)
	require.Equal(t, int64(7), cfg7.target.SID.Int64())
	require.Equal(t, "pantheon_s7", cfg7.target.Database)
	require.True(t, cfg7.sources.Enabled())
	require.True(t, cfg7.sources.Allows(1))
	require.False(t, cfg7.sources.Allows(7))
	require.Equal(t, multiSIDDemoNameSeven, cfg7.wantName)
	require.True(t, cfg7.expectProfileRead)

	for name, env := range map[string]map[string]string{
		"unset_multi_sid":    {startup.EnvServerID: "7"},
		"zero_multi_sid":     {startup.EnvMultiSID: "0", startup.EnvServerID: "1"},
		"true_multi_sid":     {startup.EnvMultiSID: "true", startup.EnvServerID: "1"},
		"unsupported_sid2":   {startup.EnvMultiSID: "1", startup.EnvServerID: "2"},
		"invalid_sid_zero":   {startup.EnvMultiSID: "1", startup.EnvServerID: "0"},
		"invalid_sid_neg":    {startup.EnvMultiSID: "1", startup.EnvServerID: "-7"},
		"invalid_sid_lead":   {startup.EnvMultiSID: "1", startup.EnvServerID: "07"},
		"empty_sources":      {startup.EnvMultiSID: "1", startup.EnvServerID: "7", crossprofile.EnvProfileSources: ""},
		"self_source":        {startup.EnvMultiSID: "1", startup.EnvServerID: "7", crossprofile.EnvProfileSources: "7"},
		"duplicate_source":   {startup.EnvMultiSID: "1", startup.EnvServerID: "7", crossprofile.EnvProfileSources: "1,1"},
		"noncanonical_src":   {startup.EnvMultiSID: "1", startup.EnvServerID: "7", crossprofile.EnvProfileSources: "01"},
		"non_numeric_source": {startup.EnvMultiSID: "1", startup.EnvServerID: "1", crossprofile.EnvProfileSources: "abc"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := resolveMultiSIDConfig(multiSIDEnvOf(env))
			require.Error(t, err)
		})
	}
}

func TestMemoryUserRepoReadRawZeroSideEffects(t *testing.T) {
	t.Parallel()
	initProfile()
	require.NoError(t, loadTestCatalog())

	node := newLocalNode("boot-read-raw")
	repo := newMemoryUserRepoForUID(sidDemoUID, node, false)
	reader := &memoryProfileReader{repo: repo, localSID: startup.ServerID(7)}

	// Missing doc records a read-only probe attempt without acquiring or writing.
	_, err := reader.ReadCommittedName(t.Context(), sidDemoUID)
	require.ErrorIs(t, err, crossprofile.ErrNotFound)
	require.Equal(t, 1, repo.ProfileReads())
	require.Equal(t, 0, repo.Snapshot().acquires)

	// Wrong UID fails without recording a hit on this player's doc.
	_, err = repo.ReadRaw(t.Context(), sidDemoUID+1)
	require.ErrorIs(t, err, ownership.ErrMissing)
	require.Equal(t, 1, repo.ProfileReads())

	// Uncommitted initializing reservation returns ErrNotFound via crossprofile.ParseCommittedName.
	initRepo := newMemoryUserRepoForUID(sidDemoUID, newLocalNode("boot-init"), false)
	_, _, err = initRepo.Acquire(t.Context(), sidDemoUID, bson.M{
		"version":      int64(0),
		"sid":          int64(0),
		"initializing": true,
		"modules":      bson.M{},
	})
	require.NoError(t, err)
	initReader := &memoryProfileReader{repo: initRepo, localSID: startup.ServerID(7)}
	_, err = initReader.ReadCommittedName(t.Context(), sidDemoUID)
	require.ErrorIs(t, err, crossprofile.ErrNotFound)
	require.Equal(t, 1, initRepo.ProfileReads())

	// Seed a committed player on SID 7 and keep the session open to test ReadRaw while held.
	mgr, _ := journeyRuntimeWithSID(repo, startup.ServerID(7))
	ctx := xcontext.AppendToServerContext(
		t.Context(),
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, strconv.FormatInt(sidDemoUID, 10),
		xcontext.CtxOID, strconv.FormatInt(sidDemoUID, 10),
		xcontext.CtxColor, demoColor,
		xcontext.CtxSID, "7",
	)
	s, err := mgr.Connect(ctx, sidDemoUID, core.NewResponser(discardSend))
	require.NoError(t, err)
	require.NoError(t, s.Call(func(c life.Context, _ *ownership.Window) error {
		u := c.(core.Context).User()
		u.Basic().Name = multiSIDDemoNameSeven
		c.ChangedImmediately()
		return nil
	}))

	beforeHeld := repo.Snapshot()
	require.True(t, beforeHeld.held)

	gotWhileHeld, err := reader.ReadCommittedName(t.Context(), sidDemoUID)
	require.NoError(t, err)
	require.Equal(t, multiSIDDemoNameSeven, gotWhileHeld)
	afterHeld := repo.Snapshot()
	require.False(t, repoChanged(beforeHeld, afterHeld))
	require.Equal(t, beforeHeld.profileReads+1, afterHeld.profileReads)

	// Wrong localSID is rejected by formal ParseCommittedName with ErrWrongServer.
	wrongSIDReader := &memoryProfileReader{repo: repo, localSID: startup.ServerID(1)}
	_, err = wrongSIDReader.ReadCommittedName(t.Context(), sidDemoUID)
	require.ErrorIs(t, err, ownership.ErrWrongServer)

	// Mutating the returned slice from ReadRaw must not affect the stored repo document.
	rawWhileHeld, err := repo.ReadRaw(t.Context(), sidDemoUID)
	require.NoError(t, err)
	require.True(t, ownership.ValidSavedSnapshot(rawWhileHeld, "id", sidDemoUID))
	rawWhileHeld[0] ^= 0xff

	s.Close()
	require.NoError(t, mgr.Stop(t.Context()))

	beforeReleased := repo.Snapshot()
	require.False(t, beforeReleased.held)

	gotAfterRelease, err := reader.ReadCommittedName(t.Context(), sidDemoUID)
	require.NoError(t, err)
	require.Equal(t, multiSIDDemoNameSeven, gotAfterRelease)
	afterReleased := repo.Snapshot()
	require.False(t, repoChanged(beforeReleased, afterReleased))
	require.Equal(t, beforeReleased.profileReads+1, afterReleased.profileReads)

	rawAfterRelease, err := repo.ReadRaw(t.Context(), sidDemoUID)
	require.NoError(t, err)
	require.True(t, ownership.ValidSavedSnapshot(rawAfterRelease, "id", sidDemoUID))
	var decodedAfter db.UserProto
	require.NoError(t, bson.Unmarshal(rawAfterRelease, &decodedAfter))
	require.Equal(t, multiSIDDemoNameSeven, decodedAfter.Modules["basic"].GetBasic().GetName())
}

type stubCrossServerProfileService struct {
	intra.UnimplementedCrossServerProfileServiceServer
	fn func(context.Context, *intra.ReadCrossServerSelfProfileRequest) (*intra.ReadCrossServerSelfProfileResponse, error)
}

func (s *stubCrossServerProfileService) ReadCrossServerSelfProfile(
	ctx context.Context,
	req *intra.ReadCrossServerSelfProfileRequest,
) (*intra.ReadCrossServerSelfProfileResponse, error) {
	return s.fn(ctx, req)
}

func seedTwoMultiSIDActivations(t *testing.T, sid int64, name string) (*memoryUserRepo, [2]ownership.Token) {
	t.Helper()
	initProfile()
	require.NoError(t, loadTestCatalog())

	node := newLocalNode("boot-multi-" + strconv.FormatInt(sid, 10))
	repo := newMemoryUserRepoForUID(sidDemoUID, node, false)

	var tokens [2]ownership.Token
	for i := range 2 {
		mgr, _ := journeyRuntimeWithSID(repo, startup.ServerID(sid))
		ctx := xcontext.AppendToServerContext(
			t.Context(),
			xcontext.CtxStatus, "1",
			xcontext.CtxUID, strconv.FormatInt(sidDemoUID, 10),
			xcontext.CtxOID, strconv.FormatInt(sidDemoUID, 10),
			xcontext.CtxColor, demoColor,
			xcontext.CtxSID, strconv.FormatInt(sid, 10),
		)
		s, err := mgr.Connect(ctx, sidDemoUID, core.NewResponser(discardSend))
		require.NoError(t, err)
		if i == 0 {
			require.NoError(t, s.Call(func(c life.Context, _ *ownership.Window) error {
				u := c.(core.Context).User()
				u.Basic().Name = name
				c.ChangedImmediately()
				return nil
			}))
		}
		s.Close()
		require.NoError(t, mgr.Stop(t.Context()))
		tokens[i] = repo.Snapshot().lastToken
	}

	return repo, tokens
}

func TestMultiSIDServerWithFormalCrossServerProfileService(t *testing.T) {
	t.Parallel()

	t.Run("sid7_allows_1_to_7_concurrent_with_live_tunnel_and_zero_mutations", func(t *testing.T) {
		t.Parallel()
		repo, toks := seedTwoMultiSIDActivations(t, 7, multiSIDDemoNameSeven)
		cfg, err := resolveMultiSIDConfig(multiSIDEnvOf(map[string]string{
			startup.EnvMultiSID:            "1",
			startup.EnvServerID:            "7",
			crossprofile.EnvProfileSources: "1",
		}))
		require.NoError(t, err)

		profileSvc, err := defaultMultiSIDProfileServiceFactory(repo, cfg)
		require.NoError(t, err)

		srv := newMultiSIDServer(cfg, repo, journeyRuntimeWithSID, profileSvc)
		srv.activations = append(srv.activations, toks[0], toks[1])

		before := repo.Snapshot()
		// Hold tunnelMu to prove ReadCrossServerSelfProfile runs concurrently while a Tunnel is live.
		srv.tunnelMu.Lock()
		callCtx := incomingGateProfileContext(t.Context(), 1, demoColor)
		resp, err := srv.ReadCrossServerSelfProfile(callCtx, &intra.ReadCrossServerSelfProfileRequest{TargetSid: 7})
		srv.tunnelMu.Unlock()
		require.NoError(t, err)
		require.Equal(t, int64(7), resp.GetSid())
		require.Equal(t, multiSIDDemoNameSeven, resp.GetName())

		after := repo.Snapshot()
		require.False(t, repoChanged(before, after))
		require.Equal(t, before.acquires, after.acquires)
		require.Equal(t, before.saves, after.saves)
		require.Equal(t, before.releases, after.releases)
		require.Equal(t, before.version, after.version)
		require.Equal(t, 1, after.profileReads)

		// Disallowed source, same-SID, wrong color, and probe header are rejected without touching repo.
		rejectedCases := []struct {
			name string
			ctx  context.Context
		}{
			{name: "disallowed_source_2", ctx: incomingGateProfileContext(t.Context(), 2, demoColor)},
			{name: "same_sid_7", ctx: incomingGateProfileContext(t.Context(), 7, demoColor)},
			{name: "wrong_color", ctx: incomingGateProfileContext(t.Context(), 1, "green")},
			{
				name: "probe_header",
				ctx: metadata.NewIncomingContext(t.Context(), metadata.Pairs(
					xcontext.CtxStatus, strconv.FormatInt(int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), 10),
					xcontext.CtxUID, strconv.FormatInt(sidDemoUID, 10),
					xcontext.CtxOID, strconv.FormatInt(sidDemoUID, 10),
					xcontext.CtxSID, "1",
					xcontext.CtxColor, demoColor,
					xcontext.CtxReferer, "janus.gate.service",
					"pantheon-probe", "1",
				)),
			},
		}
		for _, tc := range rejectedCases {
			_, callErr := srv.ReadCrossServerSelfProfile(tc.ctx, &intra.ReadCrossServerSelfProfileRequest{TargetSid: 7})
			require.Equal(t, codes.PermissionDenied, status.Code(callErr), tc.name)
		}
		require.Equal(t, 1, repo.ProfileReads())

		line, err := srv.verify()
		require.NoError(t, err)
		require.Equal(t, "MULTI_SID_SAVED 7", line)
	})

	t.Run("sid1_rejects_7_to_1_reverse_read_with_zero_repo_reads", func(t *testing.T) {
		t.Parallel()
		repo, toks := seedTwoMultiSIDActivations(t, 1, multiSIDDemoNameOne)
		cfg, err := resolveMultiSIDConfig(multiSIDEnvOf(map[string]string{
			startup.EnvMultiSID: "1",
			startup.EnvServerID: "1",
		}))
		require.NoError(t, err)

		profileSvc, err := defaultMultiSIDProfileServiceFactory(repo, cfg)
		require.NoError(t, err)

		srv := newMultiSIDServer(cfg, repo, journeyRuntimeWithSID, profileSvc)
		srv.activations = append(srv.activations, toks[0], toks[1])

		before := repo.Snapshot()
		callCtx := incomingGateProfileContext(t.Context(), 7, demoColor)
		_, err = srv.ReadCrossServerSelfProfile(callCtx, &intra.ReadCrossServerSelfProfileRequest{TargetSid: 1})
		require.Equal(t, codes.PermissionDenied, status.Code(err))

		after := repo.Snapshot()
		require.False(t, repoChanged(before, after))
		require.Equal(t, 0, after.profileReads)

		line, err := srv.verify()
		require.NoError(t, err)
		require.Equal(t, "MULTI_SID_SAVED 1", line)
	})
}

func TestMultiSIDServerVerifyObservabilityNegativeCases(t *testing.T) {
	t.Parallel()

	t.Run("sid7_rejects_missing_or_bypassed_repo_read", func(t *testing.T) {
		t.Parallel()
		repo, toks := seedTwoMultiSIDActivations(t, 7, multiSIDDemoNameSeven)
		cfg, err := resolveMultiSIDConfig(multiSIDEnvOf(map[string]string{
			startup.EnvMultiSID:            "1",
			startup.EnvServerID:            "7",
			crossprofile.EnvProfileSources: "1",
		}))
		require.NoError(t, err)

		// Zero RPC calls must fail verify.
		srvNoCall := newMultiSIDServer(cfg, repo, journeyRuntimeWithSID, nil)
		srvNoCall.activations = append(srvNoCall.activations, toks[0], toks[1])
		_, err = srvNoCall.verify()
		require.Error(t, err)

		// Stub succeeding without hitting repo.ReadRaw must fail verify.
		bypassSvc := &stubCrossServerProfileService{
			fn: func(_ context.Context, _ *intra.ReadCrossServerSelfProfileRequest) (*intra.ReadCrossServerSelfProfileResponse, error) {
				return &intra.ReadCrossServerSelfProfileResponse{Sid: 7, Name: multiSIDDemoNameSeven}, nil
			},
		}
		srvBypass := newMultiSIDServer(cfg, repo, journeyRuntimeWithSID, bypassSvc)
		srvBypass.activations = append(srvBypass.activations, toks[0], toks[1])
		_, err = srvBypass.ReadCrossServerSelfProfile(t.Context(), &intra.ReadCrossServerSelfProfileRequest{TargetSid: 7})
		require.NoError(t, err)
		_, err = srvBypass.verify()
		require.Error(t, err)
	})

	t.Run("sid1_rejects_unexpected_profile_read", func(t *testing.T) {
		t.Parallel()
		repo, toks := seedTwoMultiSIDActivations(t, 1, multiSIDDemoNameOne)
		cfg, err := resolveMultiSIDConfig(multiSIDEnvOf(map[string]string{
			startup.EnvMultiSID: "1",
			startup.EnvServerID: "1",
		}))
		require.NoError(t, err)

		allowSvc := &stubCrossServerProfileService{
			fn: func(ctx context.Context, _ *intra.ReadCrossServerSelfProfileRequest) (*intra.ReadCrossServerSelfProfileResponse, error) {
				_, _ = repo.ReadRaw(ctx, sidDemoUID)
				return &intra.ReadCrossServerSelfProfileResponse{Sid: 1, Name: multiSIDDemoNameOne}, nil
			},
		}
		srv := newMultiSIDServer(cfg, repo, journeyRuntimeWithSID, allowSvc)
		srv.activations = append(srv.activations, toks[0], toks[1])
		_, err = srv.ReadCrossServerSelfProfile(t.Context(), &intra.ReadCrossServerSelfProfileRequest{TargetSid: 1})
		require.NoError(t, err)
		_, err = srv.verify()
		require.Error(t, err)
	})

	t.Run("wrong_name_rejected", func(t *testing.T) {
		t.Parallel()
		repo, toks := seedTwoMultiSIDActivations(t, 1, multiSIDDemoNameSeven)
		cfg, err := resolveMultiSIDConfig(multiSIDEnvOf(map[string]string{
			startup.EnvMultiSID: "1",
			startup.EnvServerID: "1",
		}))
		require.NoError(t, err)
		srv := newMultiSIDServer(cfg, repo, journeyRuntimeWithSID, nil)
		srv.activations = append(srv.activations, toks[0], toks[1])
		_, err = srv.verify()
		require.Error(t, err)
	})
}

//nolint:paralleltest // mutates process-wide PANTHEON_MULTI_SID, PANTHEON_SID, and PANTHEON_PROFILE_SOURCES env vars.
func TestMultiSIDCLIFailsClosedOnInvalidEnv(t *testing.T) {
	t.Setenv(startup.EnvMultiSID, "")
	var out bytes.Buffer
	err := run(t.Context(), []string{"--multi-sid"}, strings.NewReader("STOP\n"), &out, &bytes.Buffer{})
	require.Error(t, err)
	require.Empty(t, out.String())

	t.Setenv(startup.EnvMultiSID, "1")
	t.Setenv(startup.EnvServerID, "7")
	t.Setenv(crossprofile.EnvProfileSources, "7")
	out.Reset()
	err = run(t.Context(), []string{"--multi-sid"}, strings.NewReader("STOP\n"), &out, &bytes.Buffer{})
	require.Error(t, err)
	require.Empty(t, out.String())
}
