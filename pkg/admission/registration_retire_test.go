package admission

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func TestRetireBetweenChecks(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"slot missing", "slot rewritten", "pending replaced", "boot missing", "boot lease missing", "boot rewritten", "registration rewritten", "pending leased", "pending rewritten", "cluster"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				store := newRegistryStore(t)
				r, s := store.start(t, "room")
				require.NoError(t, r.Register(t.Context(), s))
				synctest.Wait()
				require.True(t, r.gate.Ready())
				require.Equal(t, "drained", r.gate.BeginDrain().State)
				slot, pending := "/pantheon-local/slots/room", "/pantheon-local/pending/room"
				key := "/microservices/" + s.Name + "/" + s.ID
				store.locked(func() {
					switch fault {
					case "slot missing":
						delete(store.rows, slot)
					case "slot rewritten":
						store.rows[slot].ModRevision++
					case "pending replaced":
						store.rows[pending].Value = []byte("replacement")
					case "boot missing":
						delete(store.rows, "/pantheon/boots/DEV/"+s.Name+"/local/"+s.ID)
					case "boot lease missing":
						delete(store.leases, int64(r.boot.Lease))
					case "boot rewritten":
						store.rows[r.boot.Key].CreateRevision++
					case "pending leased":
						store.rows[pending].Lease = int64(r.lease)
					case "pending rewritten":
						store.rows[pending].ModRevision++
					case "registration rewritten":
						store.rows[key].Version++
					case "cluster":
						store.cluster++
					}
				})
				err := r.Deregister(t.Context(), s)
				require.ErrorIs(t, err, ownership.ErrFenced)
				require.ErrorIs(t, r.Deregister(context.Background(), s), ownership.ErrFenced)
				require.ErrorIs(t, r.gate.Err(), ownership.ErrFenced)
				synctest.Wait()
				require.Empty(t, store.revokes)
				require.Contains(t, store.rows, pending)
				require.Contains(t, store.rows, key)
			})
		})
	}
}

func TestCheckpointRenewals(t *testing.T) {
	t.Parallel()
	for _, saving := range []bool{true, false} {
		t.Run(map[bool]string{true: "checkpoint", false: "pre-drain"}[saving], func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				store := newRegistryStore(t)
				r, s := store.start(t, "player")
				require.NoError(t, r.Register(t.Context(), s))
				synctest.Wait()
				ownership.Progress(r.gate.node)
				r.gate.BeginDrain()
				if saving {
					ownership.BeginShutdown(r.gate.node, drainLimit)
				}
				time.Sleep(16 * time.Second)
				synctest.Wait()
				if !saving {
					require.ErrorIs(t, r.Deregister(t.Context(), s), ownership.ErrFenced)
					require.Empty(t, store.revokes)
					return
				}
				require.True(t, r.gate.node.Valid())
				require.GreaterOrEqual(t, store.renewals[int64(r.boot.Lease)], 5)
				require.GreaterOrEqual(t, store.renewals[int64(r.lease)], 16)
				require.Empty(t, store.revokes)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				require.NoError(t, r.Deregister(ctx, s))
				require.NoError(t, r.gate.Err())
				require.Equal(t, "drained", r.gate.Status().State)
				require.Empty(t, store.leases)
				require.Equal(t, s.ID, string(store.rows[r.boot.PendingKey].Value))
			})
		})
	}
}

func TestRetireNeedsDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newRegistryStore(t)
		r, s := store.start(t, "player")
		require.NoError(t, r.Register(t.Context(), s))
		synctest.Wait()
		require.True(t, r.gate.enter())
		require.Equal(t, "draining", r.gate.BeginDrain().State)
		err := r.Deregister(t.Context(), s)
		require.ErrorIs(t, err, errUnavailable)
		r.gate.leave()
		require.ErrorIs(t, r.Deregister(t.Context(), s), err)
		require.Empty(t, store.revokes)
		require.Zero(t, store.removals)
		require.Contains(t, store.rows, r.boot.PendingKey)
	})
}
