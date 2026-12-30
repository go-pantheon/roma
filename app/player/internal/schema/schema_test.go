package schema

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	admin "github.com/go-pantheon/roma/app/player/internal/app/recharge/admin/data"
	gate "github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/data"
	user "github.com/go-pantheon/roma/app/player/internal/app/user/gate/data"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/data/mongoschema"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/drivertest"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/xoptions"
)

func TestMissingOrInvalidTarget(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []*conf.Data{nil, {}, {Postgresql: &conf.Data_Postgresql{Database: "pantheon", Source: "postgres://private%zz"}}} {
		for _, check := range []func(context.Context, *conf.Data) error{Init, Verify} {
			if err := check(ctx, c); err == nil || strings.Contains(err.Error(), "private") {
				t.Fatal("must reject invalid config without disclosing it")
			}
		}
	}
}

// No SQL pool or Mongo replies are available during construction.
func TestRepositoriesDoNotInstallSchema(t *testing.T) {
	t.Parallel()
	db := pg.NewDB(nil)
	_, err := gate.NewOrderPgRepo(db, slog.Default())
	require.NoError(t, err)
	_, err = admin.NewOrderPgRepo(db, slog.Default())
	require.NoError(t, err)
	opts := options.Client()
	require.NoError(t, xoptions.SetInternalClientOptions(opts, "deployment", drivertest.NewMockDeployment()))
	client, err := mongo.Connect(opts)
	require.NoError(t, err)
	defer func() { require.NoError(t, client.Disconnect(t.Context())) }()
	_, err = user.NewUserMongoRepo(client.Database("pantheon"), nil, db)
	require.NoError(t, err)
}

func TestInitRequiresRunID(t *testing.T) {
	t.Setenv("PANTHEON_SCHEMA_MODE", "init")
	for _, bad := range []string{"", "0123456789ABCDEF0123456789ABCDEF", "0123456789abcdef0123456789abcde", " 0123456789abcdef0123456789abcdef"} {
		t.Setenv("PANTHEON_RUN_ID", bad)
		require.ErrorContains(t, Init(t.Context(), nil), "schema batch")
	}
	t.Setenv("PANTHEON_RUN_ID", "0123456789abcdef0123456789abcdef")
	require.ErrorContains(t, Init(t.Context(), nil), "PostgreSQL target")
	t.Setenv("PANTHEON_SCHEMA_MODE", "verify")
	require.ErrorContains(t, Init(t.Context(), nil), "explicit")
}

//nolint:paralleltest // mutates process environment via t.Setenv.
func TestMultiSIDVerifyAndInitBoundaries(t *testing.T) {
	t.Setenv(startup.EnvMultiSID, "0")
	require.ErrorIs(t, Verify(t.Context(), nil), startup.ErrInvalidMultiSID)
	t.Setenv("PANTHEON_SCHEMA_MODE", "init")
	require.ErrorIs(t, Init(t.Context(), nil), startup.ErrInvalidMultiSID)

	// Multi-SID SID 1 keeps primary PG+Mongo bootstrap requiring PANTHEON_RUN_ID.
	t.Setenv(startup.EnvMultiSID, "1")
	t.Setenv(startup.EnvServerID, "1")
	t.Setenv("PANTHEON_RUN_ID", "")
	require.ErrorContains(t, Init(t.Context(), nil), "schema batch")

	// Multi-SID SID > 1 uses secondary init: no PANTHEON_RUN_ID required,
	// validates pantheon_s7 + pantheon_s7_init Mongo target before PG check,
	// and requires read-only PG runtime user (never pantheon_init).
	t.Setenv(startup.EnvServerID, "7")
	t.Setenv("PANTHEON_RUN_ID", "")
	badMongo := &conf.Data{
		Mongo: &conf.Data_Mongo{
			Source:   "pantheon_init:secret-pass-7@mongo-0/pantheon?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false",
			Database: "pantheon",
		},
	}
	err := Init(t.Context(), badMongo)
	require.ErrorContains(t, err, "MongoDB schema target")
	require.NotContains(t, err.Error(), "secret-pass-7")

	pgInitFixture := (&url.URL{
		Scheme: "postgres",
		User:   url.User("pantheon_init"),
		Host:   "127.0.0.1:5432",
		Path:   "/pantheon",
	}).String()
	validSecondaryMongoWrongPG := &conf.Data{
		Postgresql: &conf.Data_Postgresql{
			Database: "pantheon",
			Source:   pgInitFixture,
		},
		Mongo: &conf.Data_Mongo{
			Source:   "pantheon_s7_init:mongo-fixture@mongo-0/pantheon_s7?authSource=admin&replicaSet=rs0&readConcernLevel=majority&w=majority&retryWrites=false",
			Database: "pantheon_s7",
		},
	}
	err = Init(t.Context(), validSecondaryMongoWrongPG)
	require.ErrorContains(t, err, "PostgreSQL target")
	require.NotContains(t, err.Error(), "mongo-fixture")

	// Direct InitForTarget must still enforce explicit PANTHEON_SCHEMA_MODE=init.
	targetS7, err := startup.StorageTargetFromEnv()
	require.NoError(t, err)
	t.Setenv("PANTHEON_SCHEMA_MODE", "verify")
	require.ErrorContains(t, InitForTarget(t.Context(), validSecondaryMongoWrongPG, targetS7), "explicit")
	t.Setenv("PANTHEON_SCHEMA_MODE", "")
	require.ErrorContains(t, InitForTarget(t.Context(), validSecondaryMongoWrongPG, targetS7), "explicit")
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestWriteSecondaryIdentity(t *testing.T) {
	t.Parallel()

	ids := mongoschema.Identity{
		User:   [16]byte{0, 17, 34, 51, 68, 85, 102, 119, 136, 153, 170, 187, 204, 221, 238, 255},
		Spaces: [16]byte{0x98, 15: 2},
	}
	var buf bytes.Buffer
	require.NoError(t, writeSecondaryIdentity(&buf, ids))
	require.Equal(t,
		"PANTHEON_USER_UUID=00112233445566778899aabbccddeeff\n"+
			"PANTHEON_SPACES_UUID=98000000000000000000000000000002\n",
		buf.String(),
	)

	require.Error(t, writeSecondaryIdentity(&buf, mongoschema.Identity{}))
	require.Error(t, writeSecondaryIdentity(nil, ids))
	require.Error(t, writeSecondaryIdentity(failingWriter{}, ids))
}
