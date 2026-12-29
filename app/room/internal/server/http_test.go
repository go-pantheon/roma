package server

import (
	"log/slog"
	"testing"

	"github.com/go-kratos/kratos/v3/transport/http"
	admin "github.com/go-pantheon/roma/app/room/internal/app/room/admin/registry"
	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/app/room/internal/intra/filter"
	intra "github.com/go-pantheon/roma/app/room/internal/intra/registry"
	"github.com/go-pantheon/roma/app/room/internal/server/registry"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/stretchr/testify/require"
)

func TestRoomHTTPExposesOnlyAdmin(t *testing.T) {
	t.Parallel()
	services := registry.NewServiceRegistrars(nil, intra.NewIntraRegistrar(nil))
	admins := registry.NewAdminRegistrars(admin.NewRoomRegistrar(nil))
	srv := NewHTTPServer(&conf.Server{Http: &conf.Server_HTTP{}}, slog.Default(), filter.NewHttpFilter(), services, admins, new(admission.Gate))
	var routes []string
	require.NoError(t, srv.WalkRoute(func(r http.RouteInfo) error {
		routes = append(routes, r.Method+" "+r.Path)
		return nil
	}))
	require.Equal(t, []string{"GET /admin/rooms/{id}"}, routes)
}
