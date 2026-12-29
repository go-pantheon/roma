package main

import (
	"context"
	"errors"
	"flag"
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
	"github.com/go-pantheon/roma/app/broadcaster/internal/server"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/ownership"
)

func newApp(node ownership.Node, hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, gate *admission.Gate) (*kratos.App, error) {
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

	drain := func() error {
		err := server.WaitDrain(context.Background(), gate)
		if err != nil {
			slog.Error("broadcaster drain failed", "inflight", gate.Status().Inflight)
		}
		return err
	}
	var app *kratos.App
	app = admission.NewApp(gate, rr, drain, []admission.Server{health, hs, gs},
		kratos.ID(node.BootID()),
		kratos.Name(label.Service),
		kratos.Version(label.Version),
		kratos.Metadata(md),
		kratos.StopTimeout(5*time.Second),
		kratos.AfterStart(func(ctx context.Context) error {
			go stopOnRetirement(ctx, node, app.Stop)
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
	path := flag.String("conf", "app/broadcaster/configs", "config path")
	flag.String("gamedata", "gen/gamedata/json", "gamedata path")
	flag.Parse()
	if flag.NArg() != 0 {
		os.Exit(2)
	}
	if err := run(*path); err != nil {
		slog.Error("broadcaster startup or lifecycle failed")
		os.Exit(1)
	}
}

func loadConfig(path string, bc *conf.Bootstrap, rc *conf.Registry) (err error) {
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	// Kratos logs the raw source on a decode error. Read a startup snapshot
	// before installing the service logger and never echo configuration values.
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	defer slog.SetDefault(previous)
	c := config.New(config.WithSource(env.NewSource(profile.OrgPrefix), file.NewSource(path)))
	defer func() { err = errors.Join(err, c.Close()) }()
	if err := c.Load(); err != nil {
		return err
	}
	if err := c.Scan(bc); err != nil {
		return err
	}
	return c.Scan(rc)
}

func run(path string) error {
	if _, err := admission.SchemaMode(false); err != nil {
		return err
	}
	if _, err := downlink.LoadGatesFromEnv(); err != nil {
		return err
	}
	var bc conf.Bootstrap
	var rc conf.Registry
	if err := loadConfig(path, &bc, &rc); err != nil {
		return err
	}
	if err := server.ValidateLabel(bc.Label); err != nil {
		return err
	}
	if bc.Label.Profile == "" || bc.Label.Color == "" || bc.Label.Version == "" ||
		bc.Server.GetHealth() == "" || bc.Server.GetHttp().GetAddr() == "" || bc.Server.GetGrpc().GetAddr() == "" ||
		bc.Data.GetRedis().GetAddr() == "" || bc.Trace == nil || bc.Log == nil {
		return errors.New("incomplete broadcaster configuration")
	}
	healthServer, err := admission.NewHealthServer(server.ServiceName, bc.Label.Service, bc.Label.Node,
		bc.Server.Health, bc.Server.Http.Addr, bc.Server.Grpc.Addr)
	if err != nil {
		return err
	}
	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)
	if err := xtime.InitSimple(bc.Label.Language); err != nil {
		return err
	}
	if err := trace.Init(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
		return err
	}
	logger := xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)
	metrics.Init(bc.Label.Service)

	app, cleanup, err := initApp(bc.Server, bc.Label, &rc, bc.Data, logger, healthServer)
	if err != nil {
		return err
	}
	defer cleanup()
	return app.Run()
}
