//go:build d2lab

package service

import (
	"context"
	"log/slog"
	"net"
	"os"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	admindata "github.com/go-pantheon/roma/app/player/internal/app/user/admin/data"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/data"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	usersvc "github.com/go-pantheon/roma/app/player/internal/app/user/gate/service"
	"github.com/go-pantheon/roma/app/player/internal/core"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	binding "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/data/mongoschema"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"google.golang.org/protobuf/proto"
)

type playerLab struct {
	db              *mongo.Database
	index           *pg.DB
	etcd            *clientv3.Client
	id              string
	pause           atomic.Bool
	started, resume chan struct{}
	resumeOnce      sync.Once
	updates         atomic.Int32
	scans           atomic.Int32
	reads           atomic.Int32
	lateID          atomic.Int64
	rejected        atomic.Bool
}

func (l *playerLab) unblock() { l.resumeOnce.Do(func() { close(l.resume) }) }

func (l *playerLab) monitor(ctx context.Context, e *event.CommandStartedEvent) {
	if e.CommandName == "find" {
		l.reads.Add(1)
	}
	if e.CommandName == "aggregate" || e.CommandName == "find" && e.Command.Lookup("filter", "id").Type != bson.TypeInt64 {
		l.scans.Add(1)
	}
	if e.CommandName != "update" {
		return
	}
	l.updates.Add(1)
	if l.pause.CompareAndSwap(true, false) {
		l.lateID.Store(e.RequestID)
		close(l.started)
		select {
		case <-l.resume:
		case <-ctx.Done():
		}
	}
}

func (l *playerLab) ack(_ context.Context, e *event.CommandSucceededEvent) {
	if e.CommandName == "update" && e.RequestID == l.lateID.Load() {
		n, ok := e.Reply.Lookup("n").AsInt64OK()
		l.rejected.Store(ok && n == 0 && e.Reply.Lookup("writeErrors").Type == 0)
	}
}

func newLab(t *testing.T) *playerLab {
	t.Helper()
	l := &playerLab{id: os.Getenv("D2_LAB_ID"), started: make(chan struct{}), resume: make(chan struct{})}
	require.Regexp(t, regexp.MustCompile("^[0-9a-f]{32}$"), l.id)
	endpoint := os.Getenv("D2_ETCD_ENDPOINT")
	opts := options.Client().ApplyURI(os.Getenv("D2_MONGO_URI"))
	if len(opts.Hosts) != 3 || opts.ReplicaSet == nil || *opts.ReplicaSet != "d2_"+l.id ||
		opts.ReadPreference == nil || opts.ReadPreference.Mode() != readpref.PrimaryMode ||
		opts.ReadConcern == nil || opts.ReadConcern.Level != "majority" || opts.WriteConcern == nil || opts.WriteConcern.W != "majority" {
		t.Fatal("isolated D2 replica set required")
	}
	for _, addr := range append([]string{endpoint}, opts.Hosts...) {
		if host, _, err := net.SplitHostPort(addr); err != nil || host != "127.0.0.1" {
			t.Fatal("D2 loopback required")
		}
	}
	client, err := mongo.Connect(opts.SetMonitor(&event.CommandMonitor{Started: l.monitor, Succeeded: l.ack}))
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, client.Disconnect(ctx))
	})
	l.db = client.Database("player_" + l.id)
	l.index = labDirectory(t)
	l.etcd, err = clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 5 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, l.etcd.Close()) })
	return l
}

type labPlayer struct {
	node   ownership.Node
	mgr    *core.Manager
	client intra.TunnelServiceClient
}

func (l *playerLab) start(t *testing.T) *labPlayer {
	t.Helper()
	_, err := l.db.Collection("user").Indexes().CreateMany(t.Context(), mongoschema.UserIndexes())
	require.NoError(t, err)
	node, retire, err := ownership.Start(l.etcd, l.id, "player", "blue")
	require.NoError(t, err)
	t.Cleanup(retire)
	repo, err := data.NewUserMongoRepo(l.db, node, l.index)
	require.NoError(t, err)
	do := domain.NewUserDomain(repo)
	log := slog.Default()
	mgr, stop := core.NewManager(log, node, do, nil)
	t.Cleanup(stop)
	user := usersvc.NewUserService(log, biz.NewUserUseCase(mgr, do, storage.NewStorageDomain(log), log))
	return &labPlayer{node, mgr, servePlayer(t, mgr, user)}
}

func (p *labPlayer) login(t *testing.T, session string, newborn bool, name string) *binding.Envelope {
	t.Helper()
	stream := open(t, p.client)
	b := bind(t, stream, session)
	require.Equal(t, p.node.BootID(), b.BootId)
	require.NoError(t, stream.Send(command(t, b, "login")))
	out, err := stream.Recv()
	require.NoError(t, err)
	reply := new(msg.SCLogin)
	require.NoError(t, proto.Unmarshal(out.Data, reply))
	require.Equal(t, msg.SCLogin_Succeeded, reply.Code)
	require.Equal(t, newborn, reply.Newborn)
	require.Equal(t, name, reply.GetUser().GetBasic().GetName())
	return b
}

func (p *labPlayer) change(ctx context.Context, name string, sid int64, immediate bool) error {
	return p.mgr.ExecuteEvent(ctx, 17, func(c life.Context) error {
		u := c.(core.Context).User()
		u.Basic().Name = name
		u.SID = sid
		if immediate {
			c.ChangedImmediately()
		} else {
			c.Changed()
		}
		return nil
	})
}

func (l *playerLab) check(t *testing.T, epoch, version, sid int64, boot, name string) {
	t.Helper()
	raw, err := l.db.Collection("user").FindOne(t.Context(), bson.M{"id": int64(17)}).Raw()
	require.NoError(t, err)
	require.Equal(t, epoch, raw.Lookup("ownership", "epoch").Int64())
	require.Equal(t, boot, raw.Lookup("ownership", "boot").StringValue())
	require.Equal(t, version, raw.Lookup("version").Int64())
	require.Equal(t, sid, raw.Lookup("sid").Int64())
	require.Equal(t, name, raw.Lookup("modules", "basic", "basic", "name").StringValue())
	require.False(t, raw.Lookup("initializing").Boolean())
	require.NotEmpty(t, raw.Lookup("ownership", "commit").StringValue())
}

func TestPlayerOwnershipLab(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	a, b := l.start(t), l.start(t)
	defer l.unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	first := a.login(t, "A", true, "test")
	l.check(t, 1, 1, 5, a.node.BootID(), "test")
	redirect := bind(t, open(t, b.client), "redirect")
	require.Equal(t, a.node.BootID(), redirect.RedirectBoot)
	require.NoError(t, a.change(ctx, "confirmed", 8, true))
	l.check(t, 1, 2, 8, a.node.BootID(), "confirmed")

	// Suspend the actual driver command after Store authorization, before Mongo
	// applies its conditional write. Retire only the boot created by this test.
	l.pause.Store(true)
	late := make(chan error, 1)
	go func() { late <- a.change(ctx, "stale", 99, true) }()
	select {
	case <-l.started:
	case <-ctx.Done():
		t.Fatal("old save did not reach driver")
	}
	a.node.Retire()
	require.Eventually(t, func() bool {
		alive, err := b.node.Alive(ctx, first.BootId)
		return err == nil && !alive
	}, 3*time.Second, 10*time.Millisecond)
	next := b.login(t, "B", false, "confirmed")
	require.NotEqual(t, first.ActivationId, next.ActivationId)
	l.check(t, 2, 2, 8, b.node.BootID(), "confirmed")
	before := l.updates.Load()
	l.unblock()
	select {
	case err := <-late:
		require.Error(t, err)
	case <-ctx.Done():
		t.Fatal("late write blocked")
	}
	require.Error(t, a.change(ctx, "late", 90, true))
	require.True(t, l.rejected.Load(), "Mongo must report zero matches for the stale command")
	require.Equal(t, before, l.updates.Load())
	l.check(t, 2, 2, 8, b.node.BootID(), "confirmed")
	require.NoError(t, b.change(ctx, "saved", 11, false))
	require.NoError(t, b.mgr.Stop(ctx))
	l.check(t, 2, 3, 11, "", "saved")
	admin := admindata.NewUserMongoRepo(l.db, slog.Default(), l.index)
	record := &dbv1.UserProto{Id: 17}
	require.NoError(t, admin.GetByID(ctx, record, []life.ModuleKey{"basic"}))
	require.Equal(t, int64(3), record.Version)
	require.Equal(t, "saved", record.Modules["basic"].GetBasic().GetName())
	matches, total, err := admin.GetList(ctx, 0, 5, map[life.ModuleKey]*dbv1.UserModuleProto{"basic": (&dbv1.UserBasicProto{Name: "saved"}).Wrap()}, []life.ModuleKey{"basic"})
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, matches, 1)
	require.Equal(t, int64(17), matches[0].Id)
	require.Zero(t, l.scans.Load(), "Mongo reads must target a single player")
	c := l.start(t)
	c.login(t, "C", false, "saved")
	l.check(t, 3, 3, 11, c.node.BootID(), "saved")
	t.Log("A v1 -> checkpoint v2 -> late save rejected after B takeover -> normal stop v3 -> C reload")
}
