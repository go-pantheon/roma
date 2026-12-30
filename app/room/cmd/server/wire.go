//go:build wireinject
// +build wireinject

// The build tag makes sure the stub is not built in the final build.

package main

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/roma/app/room/internal/app"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/app/room/internal/data"
	"github.com/go-pantheon/roma/app/room/internal/intra"
	"github.com/go-pantheon/roma/app/room/internal/server"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/google/wire"
)

// initApp init kratos application.
func initApp(*conf.Server, *conf.Label, *conf.Registry, *conf.Data, *slog.Logger, *health.Server, startup.ServerID) (*kratos.App, func(), error) {
	panic(wire.Build(intra.ProviderSet, data.ProviderSet, server.ProviderSet, app.ProviderSet, newApp))
}
