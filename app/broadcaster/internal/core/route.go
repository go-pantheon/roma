package core

import (
	"context"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/router/routetable/redis"
	"github.com/go-pantheon/fabrica-util/errors"
	redisgo "github.com/redis/go-redis/v9"
)

const serviceName = "janus.gate.interface"

type RouteTableManager struct {
	routeTable routetable.ReadOnlyRouteTable
	cache      *RouteTableCache
}

func NewRouteTableManager(rdb redisgo.UniversalClient) (*RouteTableManager, func()) {
	rt := routetable.NewReadOnlyRouteTable(redis.New(rdb), serviceName)

	return &RouteTableManager{routeTable: rt}, func() {}
}

func (m *RouteTableManager) GetEndpoint(ctx context.Context, uid int64, color string) (string, error) {
	if m.cache == nil {
		return m.CurrentEndpoint(ctx, uid, color)
	}

	return m.cache.get(ctx, uid, color)
}

// CurrentEndpoint bypasses cached hints before a non-replayable publication.
func (m *RouteTableManager) CurrentEndpoint(ctx context.Context, uid int64, color string) (string, error) {
	return m.routeTable.Get(ctx, color, uid)
}

// GetEndpoints resolves the full multicast list in one read, independent of the Push cache.
func (m *RouteTableManager) GetEndpoints(ctx context.Context, uids []int64, color string) (map[string][]int64, error) {
	if len(uids) == 0 {
		return nil, errors.New("empty multicast recipient list")
	}

	seen := make(map[int64]struct{}, len(uids))
	for _, uid := range uids {
		if uid <= 0 {
			return nil, errors.New("invalid multicast uid")
		}
		if _, ok := seen[uid]; ok {
			return nil, errors.New("duplicate multicast uid")
		}
		seen[uid] = struct{}{}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	endpoints, err := m.routeTable.BatchGet(ctx, color, uids)
	if err != nil {
		return nil, errors.WithMessage(err, "failed to get route from table")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(endpoints) != len(uids) {
		return nil, errors.New("unexpected multicast route count")
	}

	ret := make(map[string][]int64)
	for i, uid := range uids {
		endpoint := endpoints[i]
		if endpoint != "" {
			ret[endpoint] = append(ret[endpoint], uid)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return ret, nil
}

func (m *RouteTableManager) Stop(ctx context.Context) error {
	if m.cache == nil {
		return nil
	}

	return m.cache.Stop(ctx)
}
