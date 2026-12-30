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
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	"github.com/go-pantheon/roma/app/broadcaster/internal/server"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
)

const metadataSIDKey = "pantheon.sid"

func newApp(node ownership.Node, hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, gate *admission.Gate, scope core.Scope) (*kratos.App, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	if scope.MultiSID && label.GetColor() != scope.Color {
		return nil, errors.New("broadcaster scope color mismatch")
	}
	health.HandleFunc("/readyz", gate.ReadyHTTP)
	md := map[string]string{
		profile.ServiceKey: label.Service,
		profile.ProfileKey: label.Profile,
		profile.VersionKey: label.Version,
		profile.ColorKey:   label.Color,
		profile.NodeKey:    label.Node,
		"pantheon.boot":    node.BootID(),
	}
	if scope.MultiSID {
		md[metadataSIDKey] = scope.SID.String()
	}

	url, err := gs.Endpoint()
	if err != nil {
		return nil, err
	}
	profile.SetGRPCEndpoint(url)

	drain := func() error {
		err := server.WaitDrain(context.Background(), gate)
		if err != nil {
			slog.Error("broadcaster drain failed", "inflight", gate.Status().Inflight)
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
		kratos.StopTimeout(5*time.Second),
		kratos.AfterStart(func(ctx context.Context) error {
			go stopOnRetirement(ctx, node, app.Stop)
			return nil
		}),
		kratos.AfterStart(func(ctx context.Context) error {
			if !registered() || ctx.Err() != nil || gate.Err() != nil || !node.Valid() {
				return nil
			}
			startup.OpenRuntimeLogs()
			return nil
		}),
	)
	return app, nil
}

func stopOnRetirement(ctx context.Context, node ownership.Node, stop func() error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() == nil && !node.Valid() {
				if err := stop(); err != nil {
					slog.ErrorContext(ctx, "retired broadcaster shutdown failed")
				}
				return
			}
		}
	}
}

func main() {
	if handled, err := admission.Command(os.Args[1:], os.Stdout); handled {
		if err != nil {
			os.Exit(1)
		}
		return
	}
	if err := runArgs(os.Args[1:]); err != nil {
		stage, _ := startup.StageOf(err)
		startup.WriteFailure(os.Stderr, "broadcaster", stage)
		os.Exit(startup.ExitCode(err))
	}
}

func runArgs(args []string) error {
	flags := flag.NewFlagSet("broadcaster", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("conf", "app/broadcaster/configs", "config path")
	flags.String("gamedata", "gen/gamedata/json", "gamedata path")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			startup.WriteUsage(os.Stderr, "Usage of broadcaster:", flags)
			return nil
		}
		return startup.Fail(startup.StageArguments, errors.New("invalid broadcaster arguments"))
	}
	if flags.NArg() != 0 {
		return startup.Fail(startup.StageArguments, errors.New("invalid broadcaster arguments"))
	}
	return run(*path)
}

func loadConfig(path string, bc *conf.Bootstrap, rc *conf.Registry) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return startup.Fail(startup.StageConfigPath, err)
	}
	return startup.LoadSnapshot(
		[]config.Source{
			env.NewSource(profile.OrgPrefix),
			file.NewSource(absPath),
		},
		bc,
		rc,
	)
}

func validateBroadcasterBootstrap(bc *conf.Bootstrap, rc *conf.Registry) error {
	if bc == nil {
		return errors.New("missing broadcaster bootstrap configuration")
	}
	if err := server.ValidateLabel(bc.Label); err != nil {
		return err
	}
	if bc.Label.Profile == "" || bc.Label.Color == "" || bc.Label.Version == "" ||
		bc.Server.GetHealth() == "" || bc.Server.GetHttp().GetAddr() == "" || bc.Server.GetGrpc().GetAddr() == "" ||
		bc.Data.GetRedis().GetAddr() == "" || bc.Trace == nil || bc.Log == nil {
		return errors.New("incomplete broadcaster configuration")
	}
	if _, err := ownership.ParseRegistryEnv(rc.GetEtcd().GetEndpoints()); err != nil {
		return err
	}
	return nil
}

func run(path string) (err error) {
	defer startup.Recover(&err)

	if _, err := admission.SchemaMode(false); err != nil {
		return startup.Fail(startup.StageMode, err)
	}
	broadcastCfg, err := downlink.LoadBroadcastConfigFromEnv()
	if err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	startup.InstallSafeRedisLogger()

	logState := startup.SilenceLogs()
	defer logState.Restore()

	var bc conf.Bootstrap
	var rc conf.Registry
	if err := loadConfig(path, &bc, &rc); err != nil {
		return err
	}
	if err := validateBroadcasterBootstrap(&bc, &rc); err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	if broadcastCfg.Mode == downlink.BroadcastModeDiscovery {
		if !downlink.ValidateColor(bc.Label.Color) || !data.ValidateDiscoveryProfile(bc.Label.Profile) {
			return startup.Fail(startup.StageConfigRequired, errors.New("invalid broadcaster discovery label"))
		}
	}
	multiSID, err := startup.MultiSIDEnabled()
	if err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	sid, err := startup.ServerIDFromEnv()
	if err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	scope := core.Scope{
		MultiSID: multiSID,
		SID:      sid,
		Color:    bc.Label.Color,
	}
	if err := scope.Validate(); err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	healthServer, err := admission.NewHealthServer(server.ServiceName, bc.Label.Service, bc.Label.Node,
		bc.Server.Health, bc.Server.Http.Addr, bc.Server.Grpc.Addr)
	if err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)
	if err := xtime.InitSimple(bc.Label.Language); err != nil {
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

	app, cleanup, err := initApp(bc.Server, bc.Label, &rc, bc.Data, logger, healthServer, scope)
	if err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	defer cleanup()
	if err := app.Run(); err != nil {
		return startup.Fail(startup.StageLifecycle, err)
	}
	return nil
}
