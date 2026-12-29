package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	result "github.com/go-pantheon/roma/pkg/multicast"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestMulticastPreservesPublishCauseAndReport(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reject, drop string
		want               result.Report
	}{
		{"rejected", "C", "", result.Report{Missing: 1, Confirmed: 2, Rejected: 1}},
		{"lost_reply", "", "publish", result.Report{Missing: 1, Confirmed: 1, Unknown: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			p := proxy{
				values: map[string]string{routeKey(17): "A", routeKey(18): "A", routeKey(19): "B", routeKey(20): "C"},
				inbox:  make(map[string]chan string),
				batch:  3, reject: tc.reject, drop: tc.drop,
			}
			for _, topic := range []string{"A", "B", "C"} {
				p.inbox[topic] = make(chan string, 2)
			}
			var report result.Report
			var callErr error
			err := p.exchange(ctx, func(db redis.UniversalClient) error {
				svc, routes := newService(db)
				report, callErr = svc.MulticastWithReport(ctx, announcement())
				return routes.Stop(ctx)
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, report)
			require.ErrorIs(t, callErr, xerrors.ErrAPIDBFailed)
			var topics []string
			for _, cmd := range p.commands {
				if cmd.args[0] == "publish" {
					topics = append(topics, cmd.args[1])
				}
			}
			require.ElementsMatch(t, []string{"A", "B", "C"}, topics)
			if tc.drop != "" {
				require.ErrorIs(t, callErr, io.EOF)
			} else {
				var cause redis.Error
				require.ErrorAs(t, callErr, &cause)
				require.EqualError(t, cause, "ERR demo refused")
			}
		})
	}
}
