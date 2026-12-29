package main

import (
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"slices"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	gamedatareg "github.com/go-pantheon/roma/app/player/internal/app/gamedata/admin/registry"
	rechargereg "github.com/go-pantheon/roma/app/player/internal/app/recharge/admin/registry"
	storagereg "github.com/go-pantheon/roma/app/player/internal/app/storage/admin/registry"
	userreg "github.com/go-pantheon/roma/app/player/internal/app/user/admin/registry"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/intra/filter"
	"github.com/go-pantheon/roma/app/player/internal/server"
	"github.com/go-pantheon/roma/app/player/internal/server/registry"
	"github.com/go-pantheon/roma/pkg/admission"
)

func listRoutes(out io.Writer) error {
	adminRg := registry.NewAdminRegistrars(
		userreg.NewUserRegistrar(nil),
		gamedatareg.NewGamedataRegistrar(nil),
		storagereg.NewStorageRegistrar(nil),
		rechargereg.NewRechargeRegistrar(nil),
	)

	srv := server.NewHTTPServer(
		&conf.Server{Http: &conf.Server_HTTP{}},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		filter.NewHttpFilter(),
		adminRg,
		admission.New(newLocalNode(rand.Text())),
	)

	return writeRoutes(srv, out)
}

func writeRoutes(srv *khttp.Server, out io.Writer) error {
	var routes []string

	if err := srv.WalkRoute(func(info khttp.RouteInfo) error {
		routes = append(routes, info.Method+" "+info.Path)
		return nil
	}); err != nil {
		return err
	}

	slices.Sort(routes)

	for _, line := range routes {
		if _, err := fmt.Fprintln(out, line); err != nil {
			return err
		}
	}

	return nil
}
