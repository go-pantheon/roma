package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/trace"
	"github.com/go-pantheon/fabrica-kit/xlog"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/fabrica-util/xtime"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	"github.com/go-pantheon/roma/app/room/internal/placement"
	"github.com/go-pantheon/roma/app/room/internal/schema"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
)

var (
	flagConf    string
	gameDataDir string
)

func init() {
	flag.StringVar(&flagConf, "conf", "app/room/configs", "config path, eg: -conf config.yaml")
	flag.StringVar(&gameDataDir, "gamedata", "gen/gamedata/json", "config path, eg: -gamedata json")
}

func newApp(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, shard placement.Shard, node ownership.Node, rooms *biz.RoomUseCase, guilds *guild.Runtime, gate *admission.Gate) (*kratos.App, error) {
	health.HandleFunc("/readyz", gate.ReadyHTTP)
	if guilds != nil {
		health.HandleFunc("/guild-readyz", guilds.ReadyHTTP)
	}
	md := map[string]string{
		profile.ServiceKey: label.Service,
		profile.ProfileKey: label.Profile,
		profile.VersionKey: label.Version,
		profile.ColorKey:   label.Color,
		profile.NodeKey:    label.Node,
	}

	shard.Advertise(md, node)
	url, err := gs.Endpoint()
	if err != nil {
		return nil, err
	}

	profile.SetGRPCEndpoint(url)

	var app *kratos.App
	app = admission.NewApp(gate, rr, drainAll(rooms, guilds), []admission.Server{health, hs, gs},
		kratos.ID(node.BootID()),
		kratos.Name(label.Service),
		kratos.Version(label.Version),
		kratos.Metadata(md),
		kratos.StopTimeout(3*time.Second),
		kratos.AfterStart(func(ctx context.Context) error {
			go stopOnRetirement(ctx, rooms.Done(), node, app.Stop)
			return nil
		}),
	)
	return app, nil
}

func drainAll(rooms *biz.RoomUseCase, guilds *guild.Runtime) func() error {
	return func() error {
		if guilds == nil {
			if rooms == nil {
				return nil
			}
			return rooms.DrainResult()
		}
		if rooms == nil {
			return guilds.DrainResult()
		}
		var (
			roomErr  error
			guildErr error
			wg       sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			guildErr = guilds.DrainResult()
		}()
		roomErr = rooms.DrainResult()
		wg.Wait()
		return errors.Join(roomErr, guildErr)
	}
}

func stopOnRetirement(ctx context.Context, done <-chan struct{}, node ownership.Node, stop func() error) {
	select {
	case <-ctx.Done():
		return
	case <-done:
	}
	if ctx.Err() != nil || node.Valid() {
		return
	}
	if err := stop(); err != nil {
		slog.ErrorContext(ctx, "retired room shutdown failed")
	}
}

func newRoomConfig(confPath string) config.Config {
	return config.New(
		config.WithSource(
			newRoomEnvSource(profile.OrgPrefix),
			file.NewSource(confPath),
		),
	)
}

type roomEnvSource struct {
	prefix  string
	environ func() []string
}

func newRoomEnvSource(prefix string) config.Source {
	return &roomEnvSource{
		prefix:  prefix,
		environ: os.Environ,
	}
}

func (e *roomEnvSource) Load() ([]*config.KeyValue, error) {
	return e.load(e.environ()), nil
}

// Filter only the two exact raw guild env keys before prefix stripping so they
// never enter Room's Kratos general config cache or placeholder expansion,
// without mutating the process environment or removing any other keys.
func (e *roomEnvSource) load(envs []string) []*config.KeyValue {
	var kvs []*config.KeyValue
	for _, item := range envs {
		k, v, _ := strings.Cut(item, "=")
		if k == "" || k == guild.EnvMongoSource || k == guild.EnvCollectionUUID {
			continue
		}
		if e.prefix != "" {
			if !strings.HasPrefix(k, e.prefix) || k == e.prefix {
				continue
			}
			k = strings.TrimPrefix(k, e.prefix)
			k = strings.TrimPrefix(k, "_")
		}
		if k != "" {
			kvs = append(kvs, &config.KeyValue{
				Key:   k,
				Value: []byte(v),
			})
		}
	}
	return kvs
}

func (e *roomEnvSource) Watch() (config.Watcher, error) {
	return env.NewWatcher()
}

func main() {
	if handled, err := admission.Command(os.Args[1:], os.Stdout); handled {
		if err != nil {
			os.Exit(1)
		}
		return
	}
	flag.Parse()
	if flag.NArg() != 0 {
		os.Exit(2)
	}
	_, err := admission.SchemaMode(false)
	if err != nil {
		panic(err)
	}

	flagConf, err := filepath.Abs(flagConf)
	if err != nil {
		panic(err)
	}

	gameDataDir, err = filepath.Abs(gameDataDir)
	if err != nil {
		panic(err)
	}

	c := newRoomConfig(flagConf)
	defer func() {
		if err := c.Close(); err != nil {
			slog.Error("close config", "error", err)
		}
	}()

	if err := c.Load(); err != nil {
		panic(err)
	}

	var bc conf.Bootstrap
	if err := c.Scan(&bc); err != nil {
		panic(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	err = schema.Verify(ctx, bc.Data)
	cancel()
	if err != nil {
		panic("room schema verification failed")
	}
	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)

	if err := xtime.Init(xtime.Config{
		Language: xtime.Language(bc.Label.Language),
	}); err != nil {
		panic(err)
	}

	var rc conf.Registry
	if err := c.Scan(&rc); err != nil {
		panic(err)
	}

	if err := trace.Init(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
		panic(err)
	}

	logger := xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)
	metrics.Init(bc.Label.Service)

	gamedata.Load(gameDataDir)

	healthServer, err := admission.NewHealthServer("roma.room.service", bc.Label.Service, bc.Label.Node,
		bc.Server.GetHealth(), bc.Server.GetHttp().GetAddr(), bc.Server.GetGrpc().GetAddr())
	if err != nil {
		panic(err)
	}

	app, cleanup, err := initApp(bc.Server, bc.Label, &rc, bc.Data, logger, healthServer)
	if err != nil {
		panic(err)
	}
	defer cleanup()

	logger.Info("service is running", "service", bc.Label.Service)

	if err = app.Run(); err != nil {
		panic("room lifecycle failed")
	}
}
