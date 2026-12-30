package worker

import (
	"crypto/x509/pkix"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/fabrica-util/security/ecdh"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/gate/intra/v1"
	"github.com/go-pantheon/roma/mercury/internal/conf"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/go-pantheon/roma/mercury/internal/core/security"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

type testHandshakeSecrets struct {
	cliPair *certificate.KeyPair
	svrCert *certificate.Cert
}

func initTestMercuryGlobals(t *testing.T, color string, unencrypted bool, serverID int64, statusAdmin bool) testHandshakeSecrets {
	t.Helper()

	prevBoot := core.BootConf()
	t.Cleanup(func() {
		core.Init(prevBoot, slog.Default())
	})

	cliPair, err := certificate.GenKeyPair()
	require.NoError(t, err)
	cliPriPEM, err := certificate.ExportPriToPEM(cliPair.Pri)
	require.NoError(t, err)

	svrCert, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "mercury-r73-test"}, 1)
	require.NoError(t, err)

	require.NoError(t, security.Init(&conf.Secret{
		AccountAesKey:        strings.Repeat("a", 32),
		ClientCertPrivateKey: string(cliPriPEM),
		ServerCert:           string(svrCert.CertPEM),
	}))

	core.Init(&conf.Bootstrap{
		Label: &conf.Label{
			Profile:     "DEV",
			Color:       color,
			Unencrypted: unencrypted,
		},
		Gate: &conf.Gate{
			Addr: []string{"127.0.0.1:17001"},
		},
		App: &conf.App{
			FirstUid:          1,
			ServerId:          serverID,
			WorkerCount:       1,
			StatusAdmin:       statusAdmin,
			WorkMinInterval:   durationpb.New(time.Millisecond),
			HeartbeatInterval: durationpb.New(time.Hour),
		},
	}, slog.New(slog.DiscardHandler))

	return testHandshakeSecrets{
		cliPair: cliPair,
		svrCert: svrCert,
	}
}

func buildSignedSCHandshakePack(t *testing.T, svrCert *certificate.Cert, startIndex int32) []byte {
	t.Helper()

	_, svrPub, err := ecdh.GenKeyPair()
	require.NoError(t, err)

	signRes, err := certificate.Sign(svrCert.KeyPair.Pri, svrPub[:])
	require.NoError(t, err)

	scData, err := proto.Marshal(&climsg.SCHandshake{
		Pub:        svrPub[:],
		Sign:       signRes.Sign,
		Timestamp:  time.Now().Unix(),
		StartIndex: startIndex,
	})
	require.NoError(t, err)

	pktBytes, err := proto.Marshal(&clipkt.Packet{
		Mod:  int32(climod.ModuleID_System),
		Seq:  int32(cliseq.SystemSeq_Handshake),
		Data: scData,
	})
	require.NoError(t, err)
	return pktBytes
}

//nolint:paralleltest // mutates mercury core and security globals.
func TestMercuryHandshakeSIDLocationAndIdentity(t *testing.T) {
	cases := []struct {
		name         string
		uid          int64
		color        string
		unencrypted  bool
		configuredID int64
		statusAdmin  bool
		wantSID      int64
		wantStatus   intrav1.OnlineStatus
	}{
		{
			name:         "omitted_zero_sid_defaults_to_1",
			uid:          1114368,
			color:        "local",
			unencrypted:  false,
			configuredID: 0,
			statusAdmin:  false,
			wantSID:      1,
			wantStatus:   intrav1.OnlineStatus_ONLINE_STATUS_GATE,
		},
		{
			name:         "explicit_template_sid_1_unencrypted",
			uid:          1114369,
			color:        "local",
			unencrypted:  true,
			configuredID: 1,
			statusAdmin:  false,
			wantSID:      1,
			wantStatus:   intrav1.OnlineStatus_ONLINE_STATUS_GATE,
		},
		{
			name:         "explicit_positive_sid_and_color",
			uid:          1114370,
			color:        "blue",
			unencrypted:  false,
			configuredID: 7,
			statusAdmin:  false,
			wantSID:      7,
			wantStatus:   intrav1.OnlineStatus_ONLINE_STATUS_GATE,
		},
		{
			name:         "status_admin_preserved_without_downgrade",
			uid:          1114371,
			color:        "local",
			unencrypted:  false,
			configuredID: 7,
			statusAdmin:  true,
			wantSID:      7,
			wantStatus:   intrav1.OnlineStatus_ONLINE_STATUS_ADMIN,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			secrets := initTestMercuryGlobals(t, tc.color, tc.unencrypted, tc.configuredID, tc.statusAdmin)

			w := NewWorker(tc.uid, slog.New(slog.DiscardHandler))
			require.Equal(t, tc.wantSID, w.sid)

			before := time.Now().Unix()
			hsInfo, err := newHandshakeInfo(w.userId, w.sid)
			require.NoError(t, err)
			w.hsInfo = hsInfo

			rawPack, err := w.handshakePack(t.Context(), hsInfo.token, hsInfo.cliPub[:])
			require.NoError(t, err)

			var pkt clipkt.Packet
			require.NoError(t, proto.Unmarshal(rawPack, &pkt))
			require.Equal(t, tc.uid, pkt.RouteId)
			require.Equal(t, int32(climod.ModuleID_System), pkt.Mod)
			require.Equal(t, int32(cliseq.SystemSeq_Handshake), pkt.Seq)

			var cs climsg.CSHandshake
			require.NoError(t, proto.Unmarshal(pkt.Data, &cs))
			require.Equal(t, tc.wantSID, cs.ServerId)
			require.Equal(t, hsInfo.token, cs.Token)
			require.True(t, certificate.Verify(secrets.cliPair.Pub, cs.Pub, cs.Sign))

			tokenBytes, err := security.DecryptAccountToken(cs.Token)
			require.NoError(t, err)

			var tok intrav1.AuthToken
			require.NoError(t, proto.Unmarshal(tokenBytes, &tok))
			require.Equal(t, tc.uid, tok.AccountId)
			require.Equal(t, tc.wantSID, tok.ServerId)
			require.Equal(t, cs.ServerId, tok.ServerId)
			require.Equal(t, int32(1), tok.Location)
			require.Equal(t, tc.color, tok.Color)
			require.Equal(t, tc.unencrypted, tok.Unencrypted)
			require.Equal(t, tc.wantStatus, tok.Status)
			require.Greater(t, tok.Timeout, before)

			scPack := buildSignedSCHandshakePack(t, secrets.svrCert, 5)
			sess, err := w.Auth(t.Context(), scPack)
			require.NoError(t, err)
			require.Equal(t, tc.uid, sess.UID())
			require.Equal(t, tc.wantSID, sess.SID())
			require.Equal(t, tc.color, sess.Color())
			require.Equal(t, !tc.unencrypted, sess.IsCrypto())
			require.Equal(t, int32(4), sess.CSIndex())
		})
	}
}

//nolint:paralleltest // mutates mercury core and security globals.
func TestMercuryHandshakeRejectsNegativeServerID(t *testing.T) {
	secrets := initTestMercuryGlobals(t, "local", false, -1, false)

	w := NewWorker(1114368, slog.New(slog.DiscardHandler))
	require.Equal(t, int64(-1), w.sid)

	_, err := normalizeServerID(-1)
	require.Error(t, err)

	_, err = genToken(w.userId, -1)
	require.Error(t, err)

	_, err = newHandshakeInfo(w.userId, w.sid)
	require.Error(t, err)

	_, err = w.handshakePack(t.Context(), "ignored", make([]byte, 32))
	require.Error(t, err)

	scPack := buildSignedSCHandshakePack(t, secrets.svrCert, 1)
	_, err = w.Auth(t.Context(), scPack)
	require.Error(t, err)

	err = w.RunSession(t.Context(), nil)
	require.Error(t, err)
}
