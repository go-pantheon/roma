package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestBroadcastLostReply(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, multicast(ctx, lostReply, io.Discard))
}

func TestBroadcastHealthy(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, multicast(ctx, healthy, io.Discard))
}

func TestBroadcastPartialFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, multicast(ctx, partial, io.Discard))
}

func TestReadPipelineRetries(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := &proxy{drop: "mget", batch: 2, values: map[string]string{"a": "A", "b": "B"}}
	var a, b *redis.SliceCmd
	err := p.exchange(ctx, func(client redis.UniversalClient) error {
		pipe := client.Pipeline()
		a, b = pipe.MGet(ctx, "a"), pipe.MGet(ctx, "b")
		_, err := pipe.Exec(ctx)
		return err
	})
	require.NoError(t, err)
	require.Equal(t, []any{"A"}, a.Val())
	require.Equal(t, []any{"B"}, b.Val())
	require.Len(t, p.commands, 4)
	require.Equal(t, p.commands[0].connection, p.commands[1].connection)
	require.NotEqual(t, p.commands[1].connection, p.commands[2].connection)
	require.Equal(t, p.commands[2].connection, p.commands[3].connection)
	for i, key := range []string{"a", "b", "a", "b"} {
		require.Equal(t, []string{"mget", key}, p.commands[i].args)
		require.Equal(t, i == 1, p.commands[i].reply == "")
	}
}

func TestBroadcastDemo(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	require.Error(t, run(t.Context(), []string{"extra"}, &out))
	require.Empty(t, out.String())
	require.NoError(t, run(t.Context(), nil, &out))
	require.Contains(t, out.String(), "明确拒绝")
	require.Contains(t, out.String(), "未知")
	require.Contains(t, out.String(), "HTTP 与 gRPC 均拒绝非白名单来源和失权请求")
	require.Contains(t, out.String(), "排空期间拒绝新发布，在途广播确认 1 次")
	require.Contains(t, out.String(), "单推从 A 切到 B")
	require.Contains(t, out.String(), "单推和全服广播各只发布一次")
	require.Contains(t, out.String(), "广播日志脱敏核对通过\n")
	require.True(t, bytes.HasSuffix(out.Bytes(), []byte("\nBROADCAST OK\n")))
}

func TestDemoLog(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	log := slog.New(demoLog{slog.NewTextHandler(&out, nil)})
	const msg = "goroutine error occurred."
	log.Error(msg, "message", "route-table-cache-cleanup", "error", "stop by trigger")
	require.Empty(t, out.String())
	log.Error(msg, "message", "route-table-cache-cleanup", "error", "stop failed")
	log.Error(msg, "message", "another-worker", "error", "stop by trigger")
	require.Contains(t, out.String(), "stop failed")
	require.Contains(t, out.String(), "another-worker")
}
