package data

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type hookRecorderClient struct {
	redis.UniversalClient
	hooks []redis.Hook
}

func (c *hookRecorderClient) AddHook(hook redis.Hook) {
	c.hooks = append(c.hooks, hook)
}

func TestPublishPipelineNoRetryHookPurePublish(t *testing.T) {
	t.Parallel()

	hook := publishPipelineNoRetryHook{}
	ctx := t.Context()

	pub1 := redis.NewIntCmd(ctx, "publish", "topic-a", "msg-a")
	pub2 := redis.NewIntCmd(ctx, "PUBLISH", "topic-b", "msg-b")
	orig := []redis.Cmder{pub1, pub2}

	sentinelCmdErr := errors.New("partial publish error")
	sentinelPipeErr := errors.New("pipeline failed")

	var seen []redis.Cmder
	next := func(_ context.Context, cmds []redis.Cmder) error {
		seen = cmds
		cmds[1].SetErr(sentinelCmdErr)
		return sentinelPipeErr
	}

	err := hook.ProcessPipelineHook(next)(ctx, orig)
	require.ErrorIs(t, err, sentinelPipeErr)

	// Next receives a wrapped copy with NoRetry() == true on every command.
	require.Len(t, seen, 2)
	require.True(t, seen[0].NoRetry())
	require.True(t, seen[1].NoRetry())
	require.Equal(t, pub1.Args(), seen[0].Args())
	require.Equal(t, pub2.Args(), seen[1].Args())

	// Original slice and commands are not replaced or mutated to NoRetry.
	require.Same(t, pub1, orig[0])
	require.Same(t, pub2, orig[1])
	require.False(t, pub1.NoRetry())
	require.False(t, pub2.NoRetry())

	// Results written through the wrapped commands are visible on the originals,
	// and updates to the originals remain visible through the wrappers.
	require.NoError(t, pub1.Err())
	require.ErrorIs(t, pub2.Err(), sentinelCmdErr)
	pub1.SetVal(3)
	require.Equal(t, pub1.String(), seen[0].String())
}

func TestPublishPipelineNoRetryHookPassthroughNonPure(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cases := []struct {
		name string
		cmds []redis.Cmder
	}{
		{
			name: "empty",
			cmds: []redis.Cmder{},
		},
		{
			name: "non_publish_only",
			cmds: []redis.Cmder{
				redis.NewSliceCmd(ctx, "mget", "k1", "k2"),
				redis.NewStringCmd(ctx, "get", "k3"),
			},
		},
		{
			name: "mixed_publish_and_get",
			cmds: []redis.Cmder{
				redis.NewIntCmd(ctx, "publish", "topic-a", "msg-a"),
				redis.NewStringCmd(ctx, "get", "k1"),
			},
		},
		{
			name: "mixed_get_and_publish",
			cmds: []redis.Cmder{
				redis.NewStringCmd(ctx, "get", "k1"),
				redis.NewIntCmd(ctx, "publish", "topic-a", "msg-a"),
			},
		},
		{
			name: "publish_with_nil_entry",
			cmds: []redis.Cmder{
				redis.NewIntCmd(ctx, "publish", "topic-a", "msg-a"),
				nil,
			},
		},
	}

	hook := publishPipelineNoRetryHook{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var seen []redis.Cmder
			err := hook.ProcessPipelineHook(func(_ context.Context, cmds []redis.Cmder) error {
				seen = cmds
				return nil
			})(ctx, tc.cmds)
			require.NoError(t, err)
			require.Len(t, seen, len(tc.cmds))
			for i, cmd := range tc.cmds {
				if cmd == nil {
					require.Nil(t, seen[i])
					continue
				}
				require.Same(t, cmd, seen[i])
				require.False(t, seen[i].NoRetry())
			}
		})
	}
}

func TestPublishPipelineNoRetryHookSingleAndDialUnchanged(t *testing.T) {
	t.Parallel()

	hook := publishPipelineNoRetryHook{}
	ctx := t.Context()

	pub := redis.NewIntCmd(ctx, "publish", "topic-single", "payload")
	var seenCmd redis.Cmder
	err := hook.ProcessHook(func(_ context.Context, cmd redis.Cmder) error {
		seenCmd = cmd
		return nil
	})(ctx, pub)
	require.NoError(t, err)
	require.Same(t, pub, seenCmd)
	require.False(t, seenCmd.NoRetry())

	dialErr := errors.New("dial sentinel")
	var gotNet, gotAddr string
	conn, err := hook.DialHook(func(_ context.Context, network, addr string) (net.Conn, error) {
		gotNet = network
		gotAddr = addr
		return nil, dialErr
	})(ctx, "tcp", "127.0.0.1:6379")
	require.Nil(t, conn)
	require.ErrorIs(t, err, dialErr)
	require.Equal(t, "tcp", gotNet)
	require.Equal(t, "127.0.0.1:6379", gotAddr)
}

func TestPublishHookPreservesClientAndCleanup(t *testing.T) {
	t.Parallel()
	pingErr := errors.New("ping failed")
	for _, initErr := range []error{nil, pingErr} {
		rec := &hookRecorderClient{}
		stopped := false
		client, cleanup, err := withPublishHook(rec, func() { stopped = true }, initErr)
		require.ErrorIs(t, err, initErr)
		require.Same(t, rec, client)
		cleanup()
		require.True(t, stopped)
		if initErr == nil {
			require.Equal(t, []redis.Hook{publishPipelineNoRetryHook{}}, rec.hooks)
		} else {
			require.Empty(t, rec.hooks)
		}
	}
}
