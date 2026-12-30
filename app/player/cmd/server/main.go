package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"path/filepath"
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
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/app/player/internal/crossprofile"
	"github.com/go-pantheon/roma/app/player/internal/schema"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/constants"
)

const metadataSIDKey = "pantheon.sid"

func newApp(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, node ownership.Node, mgr *core.Manager, gate *admission.Gate, sid startup.ServerID) (*kratos.App, error) {
	if !sid.Valid() {
		return nil, startup.ErrInvalidServerID
	}
	health.HandleFunc("/readyz", gate.ReadyHTTP)
	md := map[string]string{
		profile.ServiceKey: label.Service,
		profile.ProfileKey: label.Profile,
		profile.VersionKey: label.Version,
		profile.ColorKey:   label.Color,
		profile.NodeKey:    label.Node,
		"pantheon.boot":    node.BootID(),
		metadataSIDKey:     sid.String(),
	}

	url, err := gs.Endpoint()
	if err != nil {
		return nil, err
	}

	profile.SetGRPCEndpoint(url)

	drain := func() error {
		stop, cancel := context.WithTimeout(context.Background(), constants.ManagerStopTimeout)
		defer cancel()
		err := mgr.Stop(stop)
		if err != nil {
			report := mgr.DrainReport()
			slog.Error("player drain failed", "complete", report.Complete,
				"pending", report.Pending, "unknown", report.Unknown,
				"first_failure", report.First != nil, "deadline_expired", stop.Err() != nil)
		}
		return err
	}
	trackedRR, registered := startup.ObserveRegistrar(rr)
	var app *kratos.App
	app = admission.NewApp(gate, trackedRR, drain, []admission.Server{health, hs, gs},
		kratos.ID(node.BootID()),
		kratos.Name(label.Service),
		kratos.Version(label.Version),
		kratos.Metadata(md),
		kratos.StopTimeout(constants.WorkerPersistTimeout),
		kratos.AfterStart(func(ctx context.Context) error {
			go stopOnRetirement(ctx, node.Valid, app.Stop)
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

func stopOnRetirement(ctx context.Context, valid func() bool, stop func() error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return
		}
		if valid() {
			continue
		}
		if err := stop(); err != nil {
			slog.ErrorContext(ctx, "retired player shutdown failed")
		}
		return
	}
}

func loadPlayerConfig(confPath string, targets ...any) error {
	return startup.LoadSnapshot(
		[]config.Source{
			env.NewSource(profile.OrgPrefix),
			file.NewSource(confPath),
		},
		targets...,
	)
}

func validatePlayerBootstrap(bc *conf.Bootstrap, rc *conf.Registry, initialize bool) error {
	if bc == nil || bc.Data == nil {
		return errors.New("missing player data configuration")
	}
	pg := bc.Data.GetPostgresql()
	mg := bc.Data.GetMongo()
	if pg.GetSource() == "" || pg.GetDatabase() == "" || mg.GetSource() == "" || mg.GetDatabase() == "" {
		return errors.New("incomplete player database configuration")
	}
	if initialize {
		return nil
	}
	if bc.Label == nil || bc.Label.Service == "" || bc.Label.Profile == "" ||
		bc.Label.Color == "" || bc.Label.Version == "" ||
		bc.Data.GetRedis().GetAddr() == "" ||
		bc.Server == nil || bc.Server.GetHttp().GetAddr() == "" || bc.Server.GetGrpc().GetAddr() == "" ||
		bc.Trace == nil || bc.Log == nil {
		return errors.New("incomplete player service configuration")
	}
	if _, err := ownership.ParseRegistryEnv(rc.GetEtcd().GetEndpoints()); err != nil {
		return err
	}
	return nil
}

func loadGameData(dir string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("gamedata load failed")
		}
	}()
	gamedata.Load(dir)
	return nil
}

func run(args []string) (err error) {
	defer startup.Recover(&err)

	flags := flag.NewFlagSet("player", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	confPath := flags.String("conf", "app/player/configs", "config path, eg: -conf config.yaml")
	gameDataDir := flags.String("gamedata", "gen/gamedata/json", "gamedata path, eg: -gamedata json")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			startup.WriteUsage(os.Stderr, "Usage of player:", flags)
			return nil
		}
		return startup.Fail(startup.StageArguments, errors.New("invalid player arguments"))
	}
	if flags.NArg() != 0 {
		return startup.Fail(startup.StageArguments, errors.New("invalid player arguments"))
	}
	initialize, err := admission.SchemaMode(true)
	if err != nil {
		return startup.Fail(startup.StageMode, err)
	}
	absConf, err := filepath.Abs(*confPath)
	if err != nil {
		return startup.Fail(startup.StageConfigPath, err)
	}
	absGameData, err := filepath.Abs(*gameDataDir)
	if err != nil {
		return startup.Fail(startup.StageConfigPath, err)
	}

	startup.InstallSafeRedisLogger()

	logState := startup.SilenceLogs()
	defer logState.Restore()

	var bc conf.Bootstrap
	var rc conf.Registry
	if initialize {
		if err := loadPlayerConfig(absConf, &bc); err != nil {
			return err
		}
	} else {
		if err := loadPlayerConfig(absConf, &bc, &rc); err != nil {
			return err
		}
	}
	if err := validatePlayerBootstrap(&bc, &rc, initialize); err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	sid, err := startup.ServerIDFromEnv()
	if err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	multiSID, err := startup.MultiSIDEnabled()
	if err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	deliveryEnabled, err := settlement.DeliveryEnabled()
	if err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	if multiSID && deliveryEnabled {
		return startup.Fail(startup.StageConfigRequired, startup.ErrMultiSIDForbidden)
	}
	profileSources, err := crossprofile.ProfileSourcesFromEnv(sid, multiSID)
	if err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}

	if initialize {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := schema.Init(ctx, bc.Data); err != nil {
			return startup.Fail(startup.StageSchemaInit, err)
		}
		return nil
	}
	return servePlayer(&bc, &rc, sid, profileSources, absGameData, logState)
}

func servePlayer(bc *conf.Bootstrap, rc *conf.Registry, sid startup.ServerID, profileSources crossprofile.ProfileSources, gameDataDir string, logState startup.LogState) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	err := schema.Verify(ctx, bc.Data)
	cancel()
	if err != nil {
		return startup.Fail(startup.StageSchemaVerify, err)
	}
	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)
	if err := xtime.InitSimple(bc.Label.Language); err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	if err := trace.Init(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	metrics.Init(bc.Label.Service)
	if err := loadGameData(gameDataDir); err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	healthServer, err := admission.NewHealthServer("roma.player.service", bc.Label.Service, bc.Label.Node,
		bc.Server.GetHealth(), bc.Server.GetHttp().GetAddr(), bc.Server.GetGrpc().GetAddr())
	if err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	logger, disarmLogs := startup.InstallGatedLogger(func() *slog.Logger {
		return xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)
	}, logState)
	defer disarmLogs()

	app, cleanup, err := initApp(bc.Server, bc.Label, bc.Recharge, rc, bc.Data, logger, healthServer, sid, profileSources)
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
		startup.WriteFailure(os.Stderr, "player", stage)
		os.Exit(startup.ExitCode(err))
	}
}
