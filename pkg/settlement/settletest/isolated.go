//go:build integration

// Package settletest allocates a fresh database on each test service.
package settletest

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type Fixture struct {
	Name, DSN, URI string
	DB             *pg.DB
	Mongo          *mongo.Database
}

func New(t testing.TB) Fixture {
	t.Helper()
	ctx := t.Context()
	name := "settle_" + strings.ToLower(rand.Text())
	u, err := url.Parse(os.Getenv("D2_POSTGRES_DSN"))
	if err != nil || u.Path != "/postgres" || u.Query().Has("dbname") || u.Query().Has("database") {
		t.Fatal("provide a PostgreSQL admin URL ending in /postgres")
	}
	admin, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal("admin connection failed")
	}
	t.Cleanup(func() {
		if admin.Close(context.Background()) != nil {
			t.Error("admin close failed")
		}
	})
	ident := pgx.Identifier{name}.Sanitize()
	if _, err = admin.Exec(ctx, "CREATE DATABASE "+ident); err != nil {
		t.Fatal("cannot create isolated database")
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(cleanup, "DROP DATABASE "+ident); err != nil {
			t.Error("cannot drop isolated database", name)
		}
	})
	u.Path = "/" + name
	pool, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal("pool configuration failed")
	}
	t.Cleanup(pool.Close)
	var actual string
	if pool.QueryRow(ctx, "SELECT current_database()").Scan(&actual) != nil || actual != name {
		t.Fatal("wrong test database")
	}
	uri := os.Getenv("D2_MONGO_URI")
	if uri == "" {
		t.Fatal("D2_MONGO_URI required")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetRetryWrites(false).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		t.Fatal("mongo configuration failed")
	}
	t.Cleanup(func() {
		if client.Disconnect(context.Background()) != nil {
			t.Error("mongo disconnect failed")
		}
	})
	db := client.Database(name)
	var hello struct {
		SetName string `bson:"setName"`
	}
	if db.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello) != nil || hello.SetName == "" {
		t.Fatal("test replica set required")
	}
	if db.CreateCollection(ctx, "pvp_evidence") != nil {
		t.Fatal("cannot create fresh test collection")
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if db.Drop(cleanup) != nil {
			t.Error("cannot drop isolated mongo database", name)
		}
	})
	return Fixture{name, u.String(), uri, pg.NewDB(pool), db}
}
