package admission

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestRegistrationEndpoints(t *testing.T) {
	t.Parallel()
	ep := []string{"http://10.42.0.2:8100", "http://10.42.0.2:8000", "grpc://10.42.0.2:9100"}
	require.True(t, validEndpoints(ep))
	require.False(t, validEndpoints(ep[:2]))
	for _, bad := range []string{"", "grpc://10.42.0.2:0", "grpc://0.0.0.0:9100", "http://10.42.0.2:8000",
		"grpc://10.42.0.2:8100", "grpc://10.42.0.3:9100", "grpc://10.42.0.2:9100/path"} {
		ep[2] = bad
		require.False(t, validEndpoints(ep))
	}
}

func TestFencedBeforeRegistration(t *testing.T) {
	t.Parallel()
	n := new(testNode)
	g := New(n)
	check := func(context.Context) error { return context.DeadlineExceeded }
	g.Refresh(t.Context(), check)
	require.Equal(t, "unavailable", g.Status().State)
	ok := func(context.Context) error { return nil }
	g.Refresh(t.Context(), ok)
	require.True(t, g.Ready())
	g.Refresh(t.Context(), func(context.Context) error { return errCollectionChanged })
	require.False(t, n.Valid())
	g.Refresh(t.Context(), ok)
	require.Equal(t, "failed", g.Status().State)
	require.ErrorIs(t, g.Err(), errCollectionChanged)
}

func TestCollectionIdentity(t *testing.T) {
	t.Parallel()
	id := &bson.Binary{Subtype: 4, Data: make([]byte, 16)}
	id.Data[0] = 1
	specs := []mongo.CollectionSpecification{{Name: "user", Type: "collection", UUID: id}}
	first, err := identity(specs, "user")
	require.NoError(t, err)
	id.Data[0] = 2
	next, err := identity(specs, "user")
	require.NoError(t, err)
	require.NotEqual(t, first, next)
	_, err = identity(nil, "user")
	require.ErrorIs(t, err, errCollectionChanged)
	_, err = identity(specs, "spaces")
	require.ErrorIs(t, err, errCollectionChanged)
}

func serviceInstance(role, id string) *registry.ServiceInstance {
	name := "roma." + role + ".service"
	slot := role
	if role == "broadcaster" {
		slot = "broadcaster-0"
	}
	s := &registry.ServiceInstance{
		ID: id, Name: name, Version: "v0.0.1",
		Metadata: map[string]string{"svc": name, "ver": "v0.0.1", "profile": "DEV", "color": "local",
			"node": slot, "pantheon.boot": id},
		Endpoints: []string{"http://10.42.0.2:8000", "http://10.42.0.2:8100", "grpc://10.42.0.2:9100"},
	}
	switch role {
	case "player":
		s.Metadata["pantheon.sid"] = "1"
	case "room":
		s.Metadata["pantheon.sid"] = "1"
		s.Metadata["pantheon.shard"], s.Metadata["pantheon.shards"] = "0", "1"
	}
	return s
}

func (store *registryStore) start(t *testing.T, role string) (*registrar, *registry.ServiceInstance) {
	t.Helper()
	name := "roma." + role + ".service"
	slot := role
	if role == "broadcaster" {
		slot = "broadcaster-0"
	}
	node, stop, err := ownership.StartForSlot(store.client, "DEV", name, "local", slot)
	require.NoError(t, err)
	t.Cleanup(stop)
	r := newRegistrar(store.client, New(node), func(context.Context) error { return nil })
	if store.client.ActiveConnection() == nil {
		r.kv = store
	}
	t.Cleanup(func() {
		prior := r.gate.Err()
		if err := r.close(""); err != nil {
			require.ErrorIs(t, prior, err)
		}
	})
	return r, serviceInstance(role, node.BootID())
}

func TestSlotPreflight(t *testing.T) {
	t.Parallel()
	for _, prefix := range []string{"slots", "pending"} {
		t.Run(prefix, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				store := newRegistryStore(t)
				key := "/pantheon-local/" + prefix + "/room"
				store.rows[key] = &mvccpb.KeyValue{Value: []byte("old"), Version: 1}
				_, _, err := ownership.StartForSlot(store.client, "DEV", "roma.room.service", "local", "room")
				require.ErrorIs(t, err, ownership.ErrFenced)
				require.Zero(t, store.writes)
				require.Empty(t, store.leases)
				require.Equal(t, "old", string(store.rows[key].Value))
			})
		})
	}
}

func TestRegistrarLifecycle(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"player", "room", "broadcaster"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				store := newRegistryStore(t)
				r, s := store.start(t, role)
				g := r.gate
				g.Refresh(t.Context(), r.check)
				require.False(t, g.Ready())
				require.NoError(t, r.Register(t.Context(), s))
				synctest.Wait()
				require.True(t, g.Ready())
				require.Regexp(t, "^[A-Z2-7]{26}$", s.ID)
				raw, err := json.Marshal(s)
				require.NoError(t, err)
				key := "/microservices/" + s.Name + "/" + s.ID
				node := s.Metadata["node"]
				slot, pending := "/pantheon-local/slots/"+node, "/pantheon-local/pending/"+node
				var boot, reg *mvccpb.KeyValue
				store.locked(func() {
					boot = store.rows["/pantheon/boots/DEV/"+s.Name+"/local/"+s.ID]
					reg = store.rows[key]
					require.Equal(t, raw, reg.Value)
					require.NotZero(t, reg.Lease)
					require.NotEqual(t, boot.Lease, reg.Lease)
					require.Less(t, boot.ModRevision, reg.CreateRevision)
					for _, row := range []*mvccpb.KeyValue{store.rows[slot], store.rows[pending]} {
						require.Equal(t, s.ID, string(row.Value))
						require.Equal(t, reg.CreateRevision, row.CreateRevision)
						require.Equal(t, reg.ModRevision, row.ModRevision)
					}
					require.Equal(t, reg.Lease, store.rows[slot].Lease)
					require.Zero(t, store.rows[pending].Lease)
					store.renewErr = context.DeadlineExceeded
				})
				tickRegistration()
				require.False(t, g.Ready())
				store.locked(func() {
					store.renewErr = nil
					store.ttl = 1
				})
				tickRegistration()
				require.False(t, g.Ready())
				store.locked(func() { store.ttl = 15 })
				tickRegistration()
				require.True(t, g.Ready())
				store.locked(func() {
					require.Positive(t, store.renewals[boot.Lease])
					require.Positive(t, store.renewals[reg.Lease])
				})
				require.Error(t, r.Register(t.Context(), s))
				other := *s
				other.ID = "another"
				require.Error(t, r.Deregister(t.Context(), &other))
				require.True(t, g.Ready())
				g.BeginDrain()
				tickRegistration()
				require.False(t, g.Ready())
				require.Contains(t, store.rows, slot)
				require.NoError(t, r.Deregister(t.Context(), s))
				require.NoError(t, r.Deregister(t.Context(), s))
				require.NoError(t, g.Err())
				require.Equal(t, 1, store.revokes[reg.Lease])
				require.NotContains(t, store.rows, key)
				require.NotContains(t, store.rows, slot)
				require.Empty(t, store.leases)
				require.Equal(t, 1, store.revokes[boot.Lease])
				require.Equal(t, 1, store.removals)
				require.Equal(t, s.ID, string(store.rows[pending].Value))
				require.Equal(t, reg.ModRevision, store.rows[pending].ModRevision)
				_, _, err = ownership.StartForSlot(store.client, "DEV", s.Name, "local", node)
				require.ErrorIs(t, err, ownership.ErrFenced)
			})
		})
	}
}

func tickRegistration() {
	time.Sleep(time.Second)
	synctest.Wait()
}

func TestDeregisterPreservesFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newRegistryStore(t)
		r, s := store.start(t, "room")
		require.NoError(t, r.Register(t.Context(), s))
		synctest.Wait()
		g := r.gate
		g.BeginDrain()
		lease := store.rows["/pantheon-local/slots/room"].Lease
		original := errors.New("checkpoint failed")
		g.RecordStop(original)
		g.RecordStop(errors.New("another failure"))
		store.locked(func() { store.revokeErr = context.DeadlineExceeded })
		err := r.Deregister(t.Context(), s)
		require.ErrorIs(t, err, original)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, "failed", g.Status().State)
		store.locked(func() { store.revokeErr = nil })
		require.ErrorIs(t, r.Deregister(t.Context(), s), original)
		require.ErrorIs(t, g.Err(), original)
		require.Zero(t, store.removals)
		require.Empty(t, store.revokes)
		require.True(t, store.leases[lease])
	})
}

func TestRegistrationRace(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newRegistryStore(t)
		a, first := store.start(t, "room")
		b, second := store.start(t, "room")
		result := make(chan error, 2)
		go func() { result <- a.Register(t.Context(), first) }()
		go func() { result <- b.Register(t.Context(), second) }()
		err1, err2 := <-result, <-result
		synctest.Wait()
		require.NotEqual(t, err1 == nil, err2 == nil)
		require.ErrorIs(t, errors.Join(err1, err2), ownership.ErrFenced)
		if !a.gate.Ready() {
			a, b, first, second = b, a, second, first
		}
		require.True(t, a.gate.Ready())
		require.False(t, b.gate.node.Valid())
		require.Len(t, store.leases, 2)
		require.NotContains(t, store.rows, "/microservices/"+second.Name+"/"+second.ID)
		slot := "/pantheon-local/slots/room"
		require.Equal(t, first.ID, string(store.rows[slot].Value))
		_, err := store.Revoke(t.Context(), clientv3.LeaseID(store.rows[slot].Lease))
		require.NoError(t, err)
		tickRegistration()
		require.False(t, a.gate.node.Valid())
		require.Len(t, store.leases, 1)
		require.ErrorIs(t, a.Deregister(t.Context(), first), ownership.ErrFenced)
		require.Contains(t, store.rows, "/pantheon/boots/DEV/"+first.Name+"/local/"+first.ID)
		require.Equal(t, first.ID, string(store.rows["/pantheon-local/pending/room"].Value))
		_, _, err = ownership.StartForSlot(store.client, "DEV", first.Name, "local", "room")
		require.ErrorIs(t, err, ownership.ErrFenced)
	})
}

func TestRegistrationRejected(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"id", "boot", "profile", "node", "sid", "missing sid", "replaced", "shard", "metadata", "dependency", "short boot", "slot", "pending", "instance", "lost boot", "lost reply"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				store := newRegistryStore(t)
				r, s := store.start(t, "room")
				key := "/microservices/" + s.Name + "/" + s.ID
				slot, pending := "/pantheon-local/slots/room", "/pantheon-local/pending/room"
				var occupied string
				switch fault {
				case "id":
					s.ID = "old"
				case "boot":
					s.Metadata["pantheon.boot"] = "old"
				case "profile", "node":
					s.Metadata[fault] = "other"
				case "sid":
					s.Metadata["pantheon.sid"] = "01"
				case "missing sid":
					delete(s.Metadata, "pantheon.sid")
				case "replaced":
					delete(s.Metadata, "profile")
					s.Metadata["extra"] = "DEV"
				case "shard":
					s.Metadata["pantheon.shard"] = "1"
				case "metadata":
					s.Metadata["extra"] = "value"
				case "dependency":
					r.check = func(context.Context) error { return context.DeadlineExceeded }
				case "short boot":
					store.locked(func() { store.ttl = 1 })
				case "slot", "pending", "instance":
					occupied = map[string]string{"slot": slot, "pending": pending, "instance": key}[fault]
					store.locked(func() {
						store.rows[occupied] = &mvccpb.KeyValue{Value: []byte("old"), Version: 1}
					})
				case "lost boot":
					store.locked(func() {
						store.beforePublish = func() {
							store.rows["/pantheon/boots/DEV/"+s.Name+"/local/"+s.ID].ModRevision++
						}
					})
				case "lost reply":
					store.locked(func() { store.loseCommit = true })
				}
				err := r.Register(t.Context(), s)
				require.Error(t, err)
				if fault == "dependency" || fault == "lost reply" {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
				synctest.Wait()
				require.False(t, r.gate.node.Valid())
				require.False(t, r.gate.Ready())
				if fault == "lost reply" || fault == "lost boot" {
					require.Empty(t, store.revokes)
					require.Len(t, store.leases, 2)
				} else {
					require.Empty(t, store.leases)
				}
				switch {
				case occupied != "":
					require.Len(t, store.rows, 1)
					require.Equal(t, "old", string(store.rows[occupied].Value))
				case fault == "lost boot":
					require.NotContains(t, store.rows, key)
					require.NotContains(t, store.rows, pending)
				case fault == "lost reply":
					require.Contains(t, store.rows, key)
					require.Contains(t, store.rows, slot)
					require.Equal(t, s.ID, string(store.rows[pending].Value))
					require.Zero(t, store.rows[pending].Lease)
				default:
					require.Empty(t, store.rows)
				}
			})
		})
	}
}

func TestRegistrationProofLoss(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"registration value", "registration lease", "registration mod", "slot lease", "slot value", "slot create",
		"pending value", "pending version", "pending create", "pending mod", "pending leased", "pending missing", "boot lease", "boot mod", "cluster", "expired"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				store := newRegistryStore(t)
				r, s := store.start(t, "player")
				require.NoError(t, r.Register(t.Context(), s))
				synctest.Wait()
				require.True(t, r.gate.Ready())
				slot, pending := "/pantheon-local/slots/player", "/pantheon-local/pending/player"
				store.locked(func() {
					reg := store.rows["/microservices/"+s.Name+"/"+s.ID]
					boot := store.rows["/pantheon/boots/DEV/"+s.Name+"/local/"+s.ID]
					switch fault {
					case "registration value":
						reg.Value = []byte("wrong endpoint")
					case "registration lease":
						reg.Lease = 99
					case "registration mod":
						reg.ModRevision++
					case "slot lease":
						store.rows[slot].Lease = 99
					case "slot value":
						store.rows[slot].Value = []byte("other")
					case "slot create":
						store.rows[slot].CreateRevision++
					case "pending value":
						store.rows[pending].Value = []byte("other")
					case "pending version":
						store.rows[pending].Version++
					case "pending create":
						store.rows[pending].CreateRevision++
					case "pending mod":
						store.rows[pending].ModRevision++
					case "pending leased":
						store.rows[pending].Lease = 99
					case "pending missing":
						delete(store.rows, pending)
					case "boot lease":
						boot.Lease = 99
					case "boot mod":
						boot.ModRevision++
					case "cluster":
						store.cluster++
					case "expired":
						store.ttl = -1
					}
				})
				tickRegistration()
				require.Equal(t, "failed", r.gate.Status().State)
				require.False(t, r.gate.node.Valid())
				require.ErrorIs(t, r.gate.Err(), ownership.ErrFenced)
				require.Len(t, store.leases, 2)
				require.Empty(t, store.revokes)
				store.locked(func() { store.cluster = 23 })
				require.ErrorIs(t, r.Deregister(t.Context(), s), ownership.ErrFenced)
				if fault == "slot lease" {
					require.EqualValues(t, 99, store.rows[slot].Lease)
				}
				if fault != "pending missing" {
					require.Contains(t, store.rows, pending)
				}
			})
		})
	}
}

func TestRegistrationCloseWithoutDeregister(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newRegistryStore(t)
		r, s := store.start(t, "player")
		require.NoError(t, r.Register(t.Context(), s))
		synctest.Wait()
		require.True(t, r.gate.Ready())
		require.ErrorIs(t, r.close(""), errUnavailable)
		tickRegistration()
		require.False(t, r.gate.Ready())
		require.Error(t, r.Register(t.Context(), s))
		require.Contains(t, store.rows, "/microservices/"+s.Name+"/"+s.ID)
		require.Contains(t, store.rows, "/pantheon-local/slots/player")
		require.Equal(t, s.ID, string(store.rows["/pantheon-local/pending/player"].Value))
	})
}

func TestBroadcasterInstance(t *testing.T) {
	t.Parallel()
	s := serviceInstance("broadcaster", rand.Text())
	require.True(t, ValidInstance(s, s.ID, false))
	require.False(t, ValidInstance(s, s.ID, true))

	s.Metadata["pantheon.sid"] = "7"
	require.False(t, ValidInstance(s, s.ID, false))
	require.True(t, ValidInstance(s, s.ID, true))

	for _, badSID := range []string{"", "0", "-1", "+1", "01", " 7", "7 ", "abc", "9223372036854775808"} {
		s.Metadata["pantheon.sid"] = badSID
		require.False(t, ValidInstance(s, s.ID, true), "badSID=%q", badSID)
		require.False(t, ValidInstance(s, s.ID, false), "badSID=%q", badSID)
	}
	delete(s.Metadata, "pantheon.sid")

	s.Name, s.Metadata["svc"] = "roma.broadcaster.service.extra", "roma.broadcaster.service.extra"
	require.False(t, ValidInstance(s, s.ID, false))
	require.False(t, ValidInstance(s, s.ID, true))
	s.Name, s.Metadata["svc"] = "roma.broadcaster.service", "roma.broadcaster.service"
	s.Metadata["pantheon.shard"] = "0"
	require.False(t, ValidInstance(s, s.ID, false))
	delete(s.Metadata, "pantheon.shard")

	for _, key := range []string{"profile", "color", "node"} {
		value := s.Metadata[key]
		delete(s.Metadata, key)
		require.False(t, ValidInstance(s, s.ID, false))
		s.Metadata["other"] = value
		require.False(t, ValidInstance(s, s.ID, false))
		delete(s.Metadata, "other")
		s.Metadata[key] = ""
		require.False(t, ValidInstance(s, s.ID, false))
		s.Metadata[key] = " " + value
		require.False(t, ValidInstance(s, s.ID, false))
		s.Metadata[key] = value
	}
}

func TestValidInstanceExactMetadataKeysAndValues(t *testing.T) {
	t.Parallel()

	for _, role := range []string{"player", "room"} {
		for _, multiSID := range []bool{false, true} {
			s := serviceInstance(role, rand.Text())
			require.True(t, ValidInstance(s, s.ID, multiSID), "role=%s multi=%v", role, multiSID)

			// Non-1 canonical positive SID is valid.
			s.Metadata["pantheon.sid"] = "7"
			require.True(t, ValidInstance(s, s.ID, multiSID))

			// Missing pantheon.sid rejected.
			delete(s.Metadata, "pantheon.sid")
			require.False(t, ValidInstance(s, s.ID, multiSID))

			// Non-canonical / non-positive pantheon.sid rejected.
			for _, badSID := range []string{"", "0", "-1", "+1", "01", " 1", "1 ", "abc", "9223372036854775808"} {
				s.Metadata["pantheon.sid"] = badSID
				require.False(t, ValidInstance(s, s.ID, multiSID), "role=%s badSID=%q", role, badSID)
			}
			s.Metadata["pantheon.sid"] = "7"

			// Common six keys must be present, non-empty, trimmed, and non-replaceable.
			for _, key := range []string{"profile", "color", "node"} {
				orig := s.Metadata[key]
				delete(s.Metadata, key)
				require.False(t, ValidInstance(s, s.ID, multiSID))
				s.Metadata["replacement"] = orig
				require.False(t, ValidInstance(s, s.ID, multiSID))
				delete(s.Metadata, "replacement")
				s.Metadata[key] = ""
				require.False(t, ValidInstance(s, s.ID, multiSID))
				s.Metadata[key] = orig + "\n"
				require.False(t, ValidInstance(s, s.ID, multiSID))
				s.Metadata[key] = orig
			}

			// Extra key rejected.
			s.Metadata["extra"] = "v"
			require.False(t, ValidInstance(s, s.ID, multiSID))
			delete(s.Metadata, "extra")
		}
	}

	// Room shard metadata must remain canonical and in range.
	room := serviceInstance("room", rand.Text())
	for _, bad := range [][2]string{{"00", "1"}, {"0", "01"}, {"1", "1"}, {"0", "0"}, {"-1", "1"}} {
		room.Metadata["pantheon.shard"], room.Metadata["pantheon.shards"] = bad[0], bad[1]
		require.False(t, ValidInstance(room, room.ID, true), "bad=%v", bad)
	}
}

//nolint:paralleltest // mutates PANTHEON_MULTI_SID process env.
func TestRegistrarFreezesMultiSIDAndEnforcesBroadcasterMode(t *testing.T) {
	// Invalid PANTHEON_MULTI_SID fails registrar construction before opening control dir.
	for _, bad := range []string{"", "0", "true", "2"} {
		t.Setenv(startup.EnvMultiSID, bad)
		store := newRegistryStore(t)
		node, stop, err := ownership.StartForSlot(store.client, "DEV", "roma.broadcaster.service", "local", "broadcaster-0")
		require.NoError(t, err)
		t.Cleanup(stop)
		_, _, err = NewRegistrarInDir(store.client, New(node), func(context.Context) error { return nil }, shortTempDir(t))
		require.ErrorIs(t, err, startup.ErrInvalidMultiSID, "bad=%q", bad)
	}

	runMode := func(t *testing.T, multiSID bool, mutateEnvAfter string, withSID bool, wantOK bool) {
		t.Helper()
		if multiSID {
			t.Setenv(startup.EnvMultiSID, "1")
		} else {
			t.Setenv(startup.EnvMultiSID, "")
			require.NoError(t, os.Unsetenv(startup.EnvMultiSID))
		}

		b := newClusterBackend()
		m1 := newClusterMember(t, "a", 77, b)
		cfg := ownership.RegistryConfig{Endpoints: []string{"10.0.0.1:2379"}, ClusterID: 77, HasClusterID: true}
		client, cleanup, err := ownership.NewRegistryClientWithConfig(cfg, "", "", dialClusterMembers(map[string]*clusterMember{
			"10.0.0.1:2379": m1,
		}))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cleanup()) })

		node, stopNode, err := ownership.StartForSlot(client, "prod", "roma.broadcaster.service", "blue", "broadcaster-0")
		require.NoError(t, err)
		defer stopNode()

		gate := New(node)
		reg, stopReg, err := NewRegistrarInDir(client, gate, func(context.Context) error { return nil }, shortTempDir(t))
		require.NoError(t, err)
		defer stopReg()

		// Mutate process env AFTER construction to prove mode is frozen at constructor time.
		if mutateEnvAfter == "" {
			require.NoError(t, os.Unsetenv(startup.EnvMultiSID))
		} else {
			t.Setenv(startup.EnvMultiSID, mutateEnvAfter)
		}

		inst := serviceInstanceFor("roma.broadcaster.service", "broadcaster-0", node.BootID())
		if withSID {
			inst.Metadata["pantheon.sid"] = "7"
		}
		err = reg.Register(t.Context(), inst)
		if wantOK {
			require.NoError(t, err)
			require.Eventually(t, gate.Ready, 3*time.Second, 20*time.Millisecond)
			gate.BeginDrain()
			require.NoError(t, reg.Deregister(t.Context(), inst))
		} else {
			require.Error(t, err)
			require.False(t, gate.Ready())
			b.mu.Lock()
			_, exists := b.rows["/microservices/"+inst.Name+"/"+inst.ID]
			b.mu.Unlock()
			require.False(t, exists)
		}
	}

	t.Run("single_server_frozen_accepts_6_keys_even_if_env_mutated", func(t *testing.T) {
		runMode(t, false, "1", false, true)
	})
	t.Run("single_server_frozen_rejects_7_keys_even_if_env_mutated", func(t *testing.T) {
		runMode(t, false, "1", true, false)
	})
	t.Run("multi_sid_frozen_rejects_6_keys_even_if_env_unset", func(t *testing.T) {
		runMode(t, true, "", false, false)
	})
	t.Run("multi_sid_frozen_accepts_7_keys_even_if_env_unset", func(t *testing.T) {
		runMode(t, true, "", true, true)
	})
}
