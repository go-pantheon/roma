package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/stretchr/testify/require"
)

func TestRoutes(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer

	require.NoError(t, run(t.Context(), []string{"--routes"}, strings.NewReader(""), &stdout, io.Discard))

	want := strings.Join([]string{
		"GET /admin/gamedata/items/list",
		"GET /admin/orders/list",
		"GET /admin/orders/{store}/{trans_id}",
		"GET /admin/users/list",
		"GET /admin/users/{id}",
		"PATCH /admin/orders/{store}/{trans_id}/ack/update",
		"POST /admin/storage/items/add",
	}, "\n") + "\n"

	require.Equal(t, want, stdout.String())

	for _, args := range [][]string{{"--routes", "--admin"}, {"--routes", "extra"}} {
		var out bytes.Buffer

		require.Error(t, run(t.Context(), args, strings.NewReader(""), &out, io.Discard))
		require.Empty(t, out.String())
	}
}

func TestWriteRoutesSortsAndPreservesDuplicates(t *testing.T) {
	t.Parallel()

	srv := khttp.NewServer()
	r := srv.Route("/")
	noop := func(khttp.Context) error { return nil }
	r.Handle("POST", "/z", noop)
	r.Handle("GET", "/dup", noop)
	r.Handle("PATCH", "/a", noop)
	r.Handle("GET", "/dup", noop)
	r.Handle("GET", "/a", noop)

	var out bytes.Buffer

	require.NoError(t, writeRoutes(srv, &out))

	want := strings.Join([]string{
		"GET /a",
		"GET /dup",
		"GET /dup",
		"PATCH /a",
		"POST /z",
	}, "\n") + "\n"

	require.Equal(t, want, out.String())
}
