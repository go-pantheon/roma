package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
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
	"github.com/go-pantheon/roma/pkg/startup"
)

const (
	defaultConfPath     = "mercury/configs"
	defaultGameDataPath = "gen/gamedata/json"
)

var (
	Name = "mercury"

	errRuntimeFailed = errors.New("mercury runtime failed")
)

type cliArgs struct {
	confPath     string
	gameDataPath string
	help         bool
}

func parseArgs(args []string, stderr io.Writer) (cliArgs, error) {
	flags := flag.NewFlagSet(Name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)

	var parsed cliArgs
	flags.StringVar(&parsed.confPath, "conf", defaultConfPath, "config path, eg: -conf config.yaml")
	flags.StringVar(&parsed.gameDataPath, "gamedata", defaultGameDataPath, "config path, eg: -gamedata json")

	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			startup.WriteUsage(stderr, "Usage of "+Name+":", flags)
			parsed.help = true
			return parsed, nil
		}
		return cliArgs{}, startup.Fail(startup.StageArguments, errors.New("invalid mercury arguments"))
	}
	if flags.NArg() != 0 {
		return cliArgs{}, startup.Fail(startup.StageArguments, errors.New("unexpected mercury positional arguments"))
	}
	return parsed, nil
}

func resolvePaths(confPath, gameDataPath string) (string, string, error) {
	if strings.TrimSpace(confPath) == "" || strings.TrimSpace(gameDataPath) == "" {
		return "", "", startup.Fail(startup.StageConfigPath, errors.New("empty path"))
	}
	absConf, err := filepath.Abs(confPath)
	if err != nil {
		return "", "", startup.Fail(startup.StageConfigPath, err)
	}
	absGameData, err := filepath.Abs(gameDataPath)
	if err != nil {
		return "", "", startup.Fail(startup.StageConfigPath, err)
	}
	return absConf, absGameData, nil
}

func validateMercuryConfig(bc *conf.Bootstrap, sc *conf.Secret) error {
	label := bc.GetLabel()
	if strings.TrimSpace(label.GetProfile()) == "" || strings.TrimSpace(label.GetColor()) == "" {
		return errors.New("missing label")
	}
	logCfg := bc.GetLog()
	if strings.TrimSpace(logCfg.GetType()) == "" || strings.TrimSpace(logCfg.GetLevel()) == "" {
		return errors.New("missing log")
	}
	addrs := bc.GetGate().GetAddr()
	if len(addrs) == 0 {
		return errors.New("missing gate addr")
	}
	for _, addr := range addrs {
		if strings.TrimSpace(addr) == "" {
			return errors.New("empty gate addr")
		}
	}
	app := bc.GetApp()
	if app == nil {
		return errors.New("missing app")
	}
	firstUID := app.GetFirstUid()
	workerCount := app.GetWorkerCount()
	if firstUID <= 0 || workerCount <= 0 || workerCount-1 > math.MaxInt64-firstUID {
		return errors.New("invalid uid range")
	}
	if app.GetServerId() < 0 {
		return errors.New("invalid server id")
	}
	if app.GetHeartbeatInterval() == nil || app.GetHeartbeatInterval().AsDuration() <= 0 {
		return errors.New("invalid heartbeat interval")
	}
	if app.GetWorkMinInterval() == nil || app.GetWorkMinInterval().AsDuration() <= 0 {
		return errors.New("invalid work min interval")
	}
	if app.GetLoginInterval() != nil && app.GetLoginInterval().AsDuration() < 0 {
		return errors.New("invalid login interval")
	}
	if strings.TrimSpace(sc.GetAccountAesKey()) == "" ||
		strings.TrimSpace(sc.GetClientCertPrivateKey()) == "" ||
		strings.TrimSpace(sc.GetServerCert()) == "" {
		return errors.New("missing secret")
	}
	return nil
}

func loadMercuryGameData(dir string) (err error) {
	logState := startup.SilenceLogs()
	defer logState.Restore()
	defer func() {
		if recover() != nil {
			err = startup.Fail(startup.StageCatalogLoad, errors.New("catalog load failed"))
		}
	}()
	gamedata.Load(dir)
	return nil
}

func runCLI(args []string, stderr io.Writer, buildRunner func(*slog.Logger) func(context.Context) error) (err error) {
	defer startup.Recover(&err)

	parsed, err := parseArgs(args, stderr)
	if err != nil || parsed.help {
		return err
	}

	logState := startup.SilenceLogs()
	defer logState.Restore()

	absConf, absGameData, err := resolvePaths(parsed.confPath, parsed.gameDataPath)
	if err != nil {
		return err
	}

	var bc conf.Bootstrap
	var sc conf.Secret
	if err = startup.LoadSnapshot(
		[]config.Source{
			env.NewSource(profile.OrgPrefix),
			file.NewSource(absConf),
		},
		&bc,
		&sc,
	); err != nil {
		return err
	}

	if err = validateMercuryConfig(&bc, &sc); err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}

	// Validate gamedata before security.Init so offline startup checks need no valid credentials;
	// when both catalog and secrets are invalid, stage=catalog_load takes precedence.
	if err = loadMercuryGameData(absGameData); err != nil {
		return err
	}

	if err = security.Init(&sc); err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}

	logState.Restore()

	logger := xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, Name, "v0.0.1", "local")
	core.Init(&bc, logger)

	logger.Info("[" + Name + "] is running")
	if err = run(context.Background(), buildRunner(logger)); err != nil {
		logger.Error("mercury stopped before completion", "error", err)
		return errRuntimeFailed
	}
	logger.Info("[" + Name + "] is completed")
	return nil
}

func main() {
	err := runCLI(os.Args[1:], os.Stderr, func(logger *slog.Logger) func(context.Context) error {
		return newNormalWorkshop(logger).Run
	})
	if err != nil {
		if stage, ok := startup.StageOf(err); ok {
			startup.WriteFailure(os.Stderr, Name, stage)
		}
		os.Exit(startup.ExitCode(err))
	}
}

func run(parent context.Context, execute func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(parent, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGINT)
	defer stop()
	return execute(ctx)
}
