package main

import (
	"context"
	"errors"
	"flag"
	"io"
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
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
)

const metadataSIDKey = "pantheon.sid"

func newApp(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, shard placement.Shard, node ownership.Node, rooms *biz.RoomUseCase, guilds *guild.Runtime, gate *admission.Gate, sid startup.ServerID) (*kratos.App, error) {
	if !sid.Valid() {
		return nil, startup.ErrInvalidServerID
	}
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
		metadataSIDKey:     sid.String(),
	}

	shard.Advertise(md, node)
	url, err := gs.Endpoint()
	if err != nil {
		return nil, err
	}

	profile.SetGRPCEndpoint(url)

	trackedRR, registered := startup.ObserveRegistrar(rr)
	var app *kratos.App
	app = admission.NewApp(gate, trackedRR, drainAll(rooms, guilds), []admission.Server{health, hs, gs},
		kratos.ID(node.BootID()),
		kratos.Name(label.Service),
		kratos.Version(label.Version),
		kratos.Metadata(md),
		kratos.StopTimeout(3*time.Second),
		kratos.AfterStart(func(ctx context.Context) error {
			go stopOnRetirement(ctx, rooms.Done(), node, app.Stop)
			return nil
		}),
		kratos.AfterStart(func(ctx context.Context) error {
			if !registered() || ctx.Err() != nil || gate.Err() != nil || !node.Valid() {
				return nil
			}
			startup.OpenRuntimeLogs()
			slog.Info("service is running", "service", label.Service)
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
			startup.SnapshotSource(newRoomEnvSource(profile.OrgPrefix)),
			startup.SnapshotSource(file.NewSource(confPath)),
		),
	)
}

func loadRoomConfig(confPath string, bc *conf.Bootstrap, rc *conf.Registry) error {
	return startup.LoadSnapshot(
		[]config.Source{
			newRoomEnvSource(profile.OrgPrefix),
			file.NewSource(confPath),
		},
		bc,
		rc,
	)
}

func validateRoomBootstrap(bc *conf.Bootstrap, rc *conf.Registry) error {
	if bc == nil || bc.Label == nil || bc.Data == nil || bc.Server == nil || bc.Trace == nil || bc.Log == nil {
		return errors.New("missing room service configuration")
	}
	if bc.Label.Service == "" || bc.Label.Profile == "" ||
		bc.Label.Color == "" || bc.Label.Version == "" ||
		bc.Data.GetMongo().GetSource() == "" || bc.Data.GetMongo().GetDatabase() == "" ||
		bc.Data.GetRedis().GetAddr() == "" ||
		bc.Server.GetHttp().GetAddr() == "" || bc.Server.GetGrpc().GetAddr() == "" {
		return errors.New("incomplete room service configuration")
	}
	if _, err := ownership.ParseRegistryEnv(rc.GetEtcd().GetEndpoints()); err != nil {
		return err
	}
	return nil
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

func run(args []string) (err error) {
	defer startup.Recover(&err)

	flags := flag.NewFlagSet("room", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	confPath := flags.String("conf", "app/room/configs", "config path, eg: -conf config.yaml")
	gameDataDir := flags.String("gamedata", "gen/gamedata/json", "config path, eg: -gamedata json")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			startup.WriteUsage(os.Stderr, "Usage of room:", flags)
			return nil
		}
		return startup.Fail(startup.StageArguments, errors.New("invalid room arguments"))
	}
	if flags.NArg() != 0 {
		return startup.Fail(startup.StageArguments, errors.New("invalid room arguments"))
	}
	if _, err := admission.SchemaMode(false); err != nil {
		return startup.Fail(startup.StageMode, err)
	}
	absConf, err := filepath.Abs(*confPath)
	if err != nil {
		return startup.Fail(startup.StageConfigPath, err)
	}
	if _, err := filepath.Abs(*gameDataDir); err != nil {
		return startup.Fail(startup.StageConfigPath, err)
	}

	startup.InstallSafeRedisLogger()

	logState := startup.SilenceLogs()
	defer logState.Restore()

	var bc conf.Bootstrap
	var rc conf.Registry
	if err := loadRoomConfig(absConf, &bc, &rc); err != nil {
		return err
	}
	if err := validateRoomBootstrap(&bc, &rc); err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	sid, err := startup.ServerIDFromEnv()
	if err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	if _, err := startup.MultiSIDEnabled(); err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	return serveRoom(&bc, &rc, sid, logState)
}

func serveRoom(bc *conf.Bootstrap, rc *conf.Registry, sid startup.ServerID, logState startup.LogState) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	err := schema.Verify(ctx, bc.Data)
	cancel()
	if err != nil {
		return startup.Fail(startup.StageSchemaVerify, err)
	}
	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)
	if err := xtime.Init(xtime.Config{
		Language: xtime.Language(bc.Label.Language),
	}); err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	if err := trace.Init(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	logger, disarmLogs := startup.InstallGatedLogger(func() *slog.Logger {
		return xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)
	}, logState)
	defer disarmLogs()
	metrics.Init(bc.Label.Service)
	healthServer, err := admission.NewHealthServer("roma.room.service", bc.Label.Service, bc.Label.Node,
		bc.Server.GetHealth(), bc.Server.GetHttp().GetAddr(), bc.Server.GetGrpc().GetAddr())
	if err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	app, cleanup, err := initApp(bc.Server, bc.Label, rc, bc.Data, logger, healthServer, sid)
	if err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	defer cleanup()

	if err := app.Run(); err != nil {
		return startup.Fail(startup.StageLifecycle, err)
	}
	return nil
}

func main() {
	if handled, err := admission.Command(os.Args[1:], os.Stdout); handled {
		if err != nil {
			os.Exit(1)
		}
		return
	}
	if err := run(os.Args[1:]); err != nil {
		stage, _ := startup.StageOf(err)
		startup.WriteFailure(os.Stderr, "room", stage)
		os.Exit(startup.ExitCode(err))
	}
}
