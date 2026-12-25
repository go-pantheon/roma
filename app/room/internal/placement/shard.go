// Package placement pins the topology and holds an exclusive shard until the
// application has drained. A crash requires a confirmed stop before recovery.
package placement

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/go-pantheon/roma/app/room/internal/conf"
	client "go.etcd.io/etcd/client/v3"
)

type Shard struct{ Index, Count int64 }

func (s Shard) Owns(id int64) bool { return id > 0 && s.Count > 0 && id%s.Count == s.Index }

func (s Shard) Advertise(md map[string]string) {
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

func Acquire(c *client.Client, label *conf.Label) (Shard, func(), error) {
	index, ok := os.LookupEnv("PANTHEON_SHARD")
	if !ok {
		index = "0"
	}
	count, ok := os.LookupEnv("PANTHEON_SHARDS")
	if !ok {
		count = "1"
	}
	shard, err := parse(index, count)
	if err != nil {
		return Shard{}, nil, err
	}
	if label.Profile == "" || label.Service == "" {
		return Shard{}, nil, fmt.Errorf("room ownership requires service and profile")
	}
	prefix := "/pantheon/owners/" + url.PathEscape(label.Profile) + "/" + url.PathEscape(label.Service) + "/" + url.PathEscape(label.Color)
	return claim(c, prefix, label.Node, shard)
}

func claim(c client.KV, prefix, node string, shard Shard) (Shard, func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	layout := prefix + "/count"
	count := strconv.FormatInt(shard.Count, 10)
	key := prefix + "/shard/" + strconv.FormatInt(shard.Index, 10)
	// First boot pins the size. An inconsistent restart cannot silently rehash.
	if _, err := c.Txn(ctx).If(client.Compare(client.Version(layout), "=", 0)).Then(client.OpPut(layout, count)).Commit(); err != nil {
		return Shard{}, nil, err
	}
	result, err := c.Txn(ctx).If(client.Compare(client.Value(layout), "=", count), client.Compare(client.Version(key), "=", 0)).Then(client.OpPut(key, node)).Commit()
	if err != nil {
		return Shard{}, nil, err
	}
	if !result.Succeeded {
		return Shard{}, nil, fmt.Errorf("shard already held or layout mismatch: %s of %s", key, count)
	}
	release := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := c.Txn(ctx).If(client.Compare(client.CreateRevision(key), "=", result.Header.Revision)).Then(client.OpDelete(key)).Commit()
		if err != nil || !res.Succeeded {
			slog.ErrorContext(ctx, "shard release unconfirmed", "key", key, "revision", result.Header.Revision, "error", err)
		}
	}
	return shard, release, nil
}
