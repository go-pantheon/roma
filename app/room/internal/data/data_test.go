package data

import (
	"testing"

	"github.com/go-pantheon/roma/app/room/internal/conf"
)

func TestDirectoryIsLazy(t *testing.T) {
	t.Parallel()
	for _, cluster := range []bool{true, false} {
		cli, closeIndex, err := NewRedisClient(&conf.Data{Redis: &conf.Data_Redis{Addr: "127.0.0.1:0", Cluster: cluster}})
		if err != nil || cli == nil {
			t.Fatal("cache availability blocked startup", err)
		}
		closeIndex()
	}
	if _, _, err := NewRedisClient(&conf.Data{}); err == nil {
		t.Fatal("missing configuration accepted")
	}
}
