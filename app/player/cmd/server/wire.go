//go:build wireinject
// +build wireinject

// The build tag makes sure the stub is not built in the final build.

package main

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/roma/app/player/internal/app"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/app/player/internal/crossprofile"
	"github.com/go-pantheon/roma/app/player/internal/data"
	"github.com/go-pantheon/roma/app/player/internal/intra"
	"github.com/go-pantheon/roma/app/player/internal/server"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/google/wire"
)

// initApp init kratos application.
func initApp(*conf.Server, *conf.Label, *conf.Recharge, *conf.Registry, *conf.Data, *slog.Logger, *health.Server, startup.ServerID, crossprofile.ProfileSources) (*kratos.App, func(), error) {
	panic(wire.Build(core.ProviderSet, intra.ProviderSet, data.ProviderSet, server.ProviderSet, app.ProviderSet, crossprofile.NewMongoReader, server.NewNode, newApp))
}
