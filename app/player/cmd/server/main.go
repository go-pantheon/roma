package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"path/filepath"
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
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/app/player/internal/schema"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/constants"
)

var (
	flagConf        string
	flagGameDataDir string
)

func init() {
	flag.StringVar(&flagConf, "conf", "app/player/configs", "config path, eg: -conf config.yaml")
	flag.StringVar(&flagGameDataDir, "gamedata", "gen/gamedata/json", "gamedata path, eg: -gamedata json")
}

func newApp(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, node ownership.Node, mgr *core.Manager, gate *admission.Gate) (*kratos.App, error) {
	health.HandleFunc("/readyz", gate.ReadyHTTP)
	md := map[string]string{
		profile.ServiceKey: label.Service,
		profile.ProfileKey: label.Profile,
		profile.VersionKey: label.Version,
		profile.ColorKey:   label.Color,
		profile.NodeKey:    label.Node,
		"pantheon.boot":    node.BootID(),
	}

	url, err := gs.Endpoint()
	if err != nil {
		return nil, err
	}

	profile.SetGRPCEndpoint(url)

	// Kratos replaces the BeforeStop error during deregistration. Keep the
	// first drain result across deregistration retries and return it from Run.
	var once sync.Once
	drain := func(ctx context.Context) error {
		once.Do(func() {
			gate.BeginDrain()
			stop, cancel := context.WithTimeout(ctx, constants.ManagerStopTimeout)
			defer cancel()
			gate.RecordStop(mgr.Stop(stop))
		})
		return gate.Err()
	}

	var app *kratos.App
	app = kratos.New(
		kratos.ID(node.BootID()),
		kratos.Name(label.Service),
		kratos.Version(label.Version),
		kratos.Metadata(md),
		kratos.Server(health, hs, gs),
		kratos.Registrar(rr),
		kratos.StopTimeout(constants.WorkerPersistTimeout),
		kratos.BeforeStart(func(context.Context) error {
			if !node.Valid() {
				return ownership.ErrFenced
			}
			return nil
		}),
		kratos.BeforeStop(drain),
		kratos.AfterStop(drain),
		kratos.AfterStart(func(ctx context.Context) error {
			go stopOnRetirement(ctx, node.Valid, app.Stop)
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
		// Kratos returns before cancelling the app if deregistration fails.
		if err := stop(); err != nil {
			slog.ErrorContext(ctx, "retired player shutdown failed", "error", err)
			ticker.Reset(time.Second)
			continue
		}
		return
	}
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
	initialize, err := admission.SchemaMode(true)
	if err != nil {
		panic(err)
	}

	flagConf, err := filepath.Abs(flagConf)
	if err != nil {
		panic(err)
	}

	flagGameDataDir, err = filepath.Abs(flagGameDataDir)
	if err != nil {
		panic(err)
	}

	c := config.New(
		config.WithSource(
			env.NewSource(profile.OrgPrefix),
			file.NewSource(flagConf),
		),
	)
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

	if initialize {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := schema.Init(ctx, bc.Data); err != nil {
			panic("player schema initialization failed")
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	err = schema.Verify(ctx, bc.Data)
	cancel()
	if err != nil {
		panic("player schema verification failed")
	}
	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)

	if err := xtime.InitSimple(bc.Label.Language); err != nil {
		panic(err)
	}

	var rc conf.Registry
	if err := c.Scan(&rc); err != nil {
		panic(err)
	}

	if err := trace.Init(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
		panic(err)
	}

	metrics.Init(bc.Label.Service)
	gamedata.Load(flagGameDataDir)

	logger := xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)

	app, cleanup, err := initApp(bc.Server, bc.Label, bc.Recharge, &rc, bc.Data, logger, health.NewServer(bc.Server.Health))
	if err != nil {
		panic(err)
	}
	defer cleanup()

	logger.Info("service is running", "service", bc.Label.Service)

	if err = app.Run(); err != nil {
		panic(err)
	}
}
