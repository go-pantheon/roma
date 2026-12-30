//go:build wireinject
// +build wireinject

// The build tag makes sure the stub is not built in the final build.

package main

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/roma/app/broadcaster/internal/app"
	"github.com/go-pantheon/roma/app/broadcaster/internal/conf"
	"github.com/go-pantheon/roma/app/broadcaster/internal/core"
	"github.com/go-pantheon/roma/app/broadcaster/internal/data"
	"github.com/go-pantheon/roma/app/broadcaster/internal/server"
	"github.com/google/wire"
)

// initApp init kratos application.
func initApp(srv *conf.Server, label *conf.Label, registry *conf.Registry, dataConf *conf.Data, logger *slog.Logger, health *health.Server, scope core.Scope) (*kratos.App, func(), error) {
	panic(wire.Build(core.ProviderSet, data.ProviderSet, server.ProviderSet, app.ProviderSet, newApp))
}
