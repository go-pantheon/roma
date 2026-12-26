package schema

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	admin "github.com/go-pantheon/roma/app/player/internal/app/recharge/admin/data"
	gate "github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/data"
	user "github.com/go-pantheon/roma/app/player/internal/app/user/gate/data"
	"github.com/go-pantheon/roma/app/player/internal/conf"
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
