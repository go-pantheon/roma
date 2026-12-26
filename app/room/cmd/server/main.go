package main

import (
	"context"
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
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/conf"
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

func newApp(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, shard placement.Shard, node ownership.Node, rooms *biz.RoomUseCase, gate *admission.Gate) (*kratos.App, error) {
	health.HandleFunc("/readyz", gate.ReadyHTTP)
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

	drain := func(context.Context) error {
		gate.BeginDrain()
		gate.RecordStop(rooms.DrainResult())
		return gate.Err()
	}
	var app *kratos.App
	app = kratos.New(
		kratos.ID(node.BootID()),
		kratos.Name(label.Service),
		kratos.Version(label.Version),
		kratos.Metadata(md),
		kratos.BeforeStart(func(context.Context) error {
			if !node.Valid() {
				return ownership.ErrFenced
			}
			return nil
		}),
		kratos.AfterStart(func(ctx context.Context) error {
			go stopOnRetirement(ctx, rooms.Done(), node, app.Stop)
			return nil
		}),
		// AfterStop surfaces the original drain result even after deregistration.
		kratos.BeforeStop(drain),
		kratos.AfterStop(drain),
		kratos.StopTimeout(3*time.Second),
		kratos.Server(health, hs, gs),
		kratos.Registrar(rr),
	)
	return app, nil
}

// Stop deregisters before cancelling transports. Retry if discovery was
// unavailable at retirement. All business paths already refuse the boot.
func stopOnRetirement(ctx context.Context, done <-chan struct{}, node ownership.Node, stop func() error) {
	select {
	case <-ctx.Done():
		return
	case <-done:
	}
	if node.Valid() {
		return
	}
	for ctx.Err() == nil {
		if err := stop(); err == nil {
			return
		} else {
			slog.ErrorContext(ctx, "retired room deregistration failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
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

	app, cleanup, err := initApp(bc.Server, bc.Label, &rc, bc.Data, logger, health.NewServer(bc.Server.Health))
	if err != nil {
		panic(err)
	}
	defer cleanup()

	logger.Info("service is running", "service", bc.Label.Service)

	if err = app.Run(); err != nil {
		panic(err)
	}
}
