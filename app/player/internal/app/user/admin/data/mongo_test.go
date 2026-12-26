package data

import (
	"testing"

	"github.com/go-pantheon/fabrica-kit/profile"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

func TestPlayerListBounds(t *testing.T) {
	t.Parallel()
	type filter = map[life.ModuleKey]*dbv1.UserModuleProto
	valid := (&dbv1.UserBasicProto{Name: "玩家"}).Wrap()
	name, err := listFilter(0, profile.MaxPageSize, filter{"basic": valid})
	require.NoError(t, err)
	require.Equal(t, "玩家", *name)
	name, err = listFilter(200, 1, nil)
	require.NoError(t, err)
	require.Nil(t, name)
	for _, f := range []filter{{"basic": nil}, {"basic": {}}, {"other": valid}, {"basic": valid, "status": valid}} {
		_, err = listFilter(0, 10, f)
		require.Error(t, err)
	}
	for _, bounds := range [][2]int64{{-1, 1}, {0, 0}, {0, -1}, {0, profile.MaxPageSize + 1}} {
		_, err = listFilter(bounds[0], bounds[1], nil)
		require.Error(t, err)
	}
}
