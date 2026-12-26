// Package placement advertises routing preferences. Only Mongo grants room ownership.
package placement

import (
	"fmt"
	"os"
	"strconv"

	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/pkg/ownership"
	client "go.etcd.io/etcd/client/v3"
)

func Start(c *client.Client, label *conf.Label) (ownership.Node, func(), error) {
	return ownership.Start(c, label.Profile, label.Service, label.Color)
}

type Shard struct{ Index, Count int64 }

func (s Shard) Prefers(id int64) bool { return id > 0 && s.Count > 0 && id%s.Count == s.Index }

func (s Shard) Advertise(md map[string]string, node ownership.Node) {
	md["pantheon.boot"] = node.BootID()
	md["pantheon.shard"] = strconv.FormatInt(s.Index, 10)
	md["pantheon.shards"] = strconv.FormatInt(s.Count, 10)
}

func parse(index, count string) (Shard, error) {
	i, e1 := strconv.ParseUint(index, 10, 31)
	n, e2 := strconv.ParseUint(count, 10, 31)
	if e1 != nil || e2 != nil || i >= n {
		return Shard{}, fmt.Errorf("invalid shard %q of %q", index, count)
	}
	return Shard{Index: int64(i), Count: int64(n)}, nil
}

func Preference() (Shard, error) {
	index, ok := os.LookupEnv("PANTHEON_SHARD")
	if !ok {
		index = "0"
	}
	count, ok := os.LookupEnv("PANTHEON_SHARDS")
	if !ok {
		count = "1"
	}
	return parse(index, count)
}
