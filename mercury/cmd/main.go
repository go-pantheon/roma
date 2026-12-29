package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xlog"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/mercury/internal/conf"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/go-pantheon/roma/mercury/internal/core/security"
)

var (
	Name        = "mercury"
	flagConf    string
	gameDataDir string
)

func init() {
	flag.StringVar(&flagConf, "conf", "mercury/configs", "config path, eg: -conf config.yaml")
	flag.StringVar(&gameDataDir, "gamedata", "gen/gamedata/json", "config path, eg: -gamedata json")
}

func main() {
	flag.Parse()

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
	if err := c.Load(); err != nil {
		panic(err)
	}

	var bc conf.Bootstrap
	if err := c.Scan(&bc); err != nil {
		panic(err)
	}

	var sc conf.Secret
	if err := c.Scan(&sc); err != nil {
		panic(err)
	}

	if err := security.Init(&sc); err != nil {
		panic(err)
	}

	logger := xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, "mercury", "v0.0.1", "local")

	core.Init(&bc, logger)
	gamedata.Load(gameDataDir)

	logger.Info("[" + Name + "] is running")

	if err = run(context.Background(), newNormalWorkshop(logger).Run); err != nil {
		logger.Error("mercury stopped before completion", "error", err)
		os.Exit(1)
	}
	logger.Info("[" + Name + "] is completed")
}

func run(parent context.Context, execute func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(parent, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGINT)
	defer stop()
	return execute(ctx)
}
