package server

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	gamedatareg "github.com/go-pantheon/roma/app/player/internal/app/gamedata/admin/registry"
	rechargereg "github.com/go-pantheon/roma/app/player/internal/app/recharge/admin/registry"
	storageadminreg "github.com/go-pantheon/roma/app/player/internal/app/storage/admin/registry"
	useradminreg "github.com/go-pantheon/roma/app/player/internal/app/user/admin/registry"
	usergatereg "github.com/go-pantheon/roma/app/player/internal/app/user/gate/registry"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/intra/filter"
	"github.com/go-pantheon/roma/app/player/internal/server/registry"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/stretchr/testify/require"
)

var expectedPlayerAdminHTTPRoutes = []string{
	"GET /admin/gamedata/items/list",
	"GET /admin/orders/list",
	"GET /admin/orders/{store}/{trans_id}",
	"GET /admin/users/list",
	"GET /admin/users/{id}",
	"PATCH /admin/orders/{store}/{trans_id}/ack/update",
	"POST /admin/storage/items/add",
}

func collectHTTPRoutes(t *testing.T, srv *khttp.Server) []string {
	t.Helper()
	var routes []string
	require.NoError(t, srv.WalkRoute(func(r khttp.RouteInfo) error {
		routes = append(routes, r.Method+" "+r.Path)
		return nil
	}))
	slices.Sort(routes)
	return routes
}

func TestPlayerHTTPExposesOnlyAdminRoutes(t *testing.T) {
	t.Parallel()

	gate := admission.New(testNode{})
	gate.Refresh(t.Context(), func(context.Context) error { return nil })

	admins := registry.NewAdminRegistrars(
		useradminreg.NewUserRegistrar(nil),
		gamedatareg.NewGamedataRegistrar(nil),
		storageadminreg.NewStorageRegistrar(nil),
		rechargereg.NewRechargeRegistrar(nil),
	)

	srv := NewHTTPServer(&conf.Server{Http: &conf.Server_HTTP{}}, slog.Default(), filter.NewHttpFilter(), admins, gate)

	require.Equal(t, expectedPlayerAdminHTTPRoutes, collectHTTPRoutes(t, srv))

	for _, oldPath := range []string{
		"/user/login",
		"/user/name/update",
		"/user/gender/set",
		"/dev/list",
		"/dev/execute",
		"/system/heartbeat",
		"/storage/use/pack",
		"/hero/level/upgrade",
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, oldPath, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		require.Equal(t, http.StatusNotFound, w.Code, "old route %s should return 404", oldPath)
	}

	for _, removedOp := range []string{
		climsg.OperationUserServiceLogin,
		climsg.OperationUserServiceUpdateName,
		climsg.OperationUserServiceSetGender,
		climsg.OperationDevServiceDevList,
		climsg.OperationDevServiceDevExecute,
		climsg.OperationSystemServiceHeartbeat,
		climsg.OperationStorageServiceUsePack,
		climsg.OperationHeroServiceHeroLevelUpgrade,
	} {
		_, ok := playerHTTPOperations[removedOp]
		require.False(t, ok, "old player HTTP operation %s should not be whitelisted", removedOp)
	}

	// Restoring an old gate registrar must violate the exact 7-route admin contract.
	usergatereg.NewUserRegistrar(nil).HttpRegister(srv)
	require.NotEqual(t, expectedPlayerAdminHTTPRoutes, collectHTTPRoutes(t, srv))
}
