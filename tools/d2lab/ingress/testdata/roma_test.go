package gate_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	binding "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	"github.com/stretchr/testify/require"
)

// Each column is one stable (UID, transport) group. A repeated connection
// number means even an unnoticed reconnect is a failure.
type step struct {
	name         string
	owner, guest string
	tcp, ws      int
}

var plan = []step{
	{"initial", "A", "A", 1, 2},
	{"canary", "B", "A", 3, 2},
	{"rollback", "A", "A", 4, 2},
	{"retry", "B", "A", 5, 2},
	{"complete", "B", "B", 5, 6},
}

type bindings map[int]string

func (seen bindings) check(r record, e *binding.Envelope, uid int64, conn int) error {
	if e.Uid != uid || e.Session == "" || e.CommandId == "" || e.Bind || e.Epoch != r.T.Epoch || e.BootId != r.T.Boot || e.ActivationId != r.T.Activation {
		return fmt.Errorf("reply identity mismatch uid=%d", uid)
	}
	for k, session := range seen {
		if (k == conn) != (session == e.Session) {
			return fmt.Errorf("unexpected session continuity uid=%d conn=%d", uid, conn)
		}
	}
	seen[conn] = e.Session
	return nil
}

func TestIngressChecks(t *testing.T) {
	t.Parallel()
	var r record
	r.T.Epoch, r.T.Boot, r.T.Activation = 1, "one", "active"
	seen := bindings{}
	e := &binding.Envelope{Uid: 17, Session: "first", CommandId: "reply", Epoch: 1, BootId: "one", ActivationId: "active"}
	require.NoError(t, seen.check(r, e, 17, 1))
	require.Error(t, seen.check(r, e, 17, 3))
	e.Session = "second"
	require.Error(t, seen.check(r, e, 17, 1))
	e.ActivationId = "replaced"
	require.Error(t, seen.check(r, e, 17, 3))
	e.ActivationId = "active"
	require.NoError(t, seen.check(r, e, 17, 3))
}

func observation(t *testing.T, stage, gate string, uid int64) *binding.Envelope {
	t.Helper()
	name := fmt.Sprintf("%s-%s-%d", stage, gate, uid)
	wait(t, name)
	root, err := os.OpenRoot(".")
	require.NoError(t, err)
	raw, err := root.ReadFile(name)
	require.NoError(t, root.Close())
	require.NoError(t, err)
	e := new(binding.Envelope)
	require.NoError(t, json.Unmarshal(raw, e))
	return e
}

func TestIngressRoma(t *testing.T) {
	t.Parallel()
	require.Equal(t, "real", os.Getenv("PAIR_MODE"))
	require.Regexp(t, "^[0-9a-f]{32}$", os.Getenv("D2_LAB_ID"))
	b := realBackend(t)
	a, da := b.create("A")
	other, db := b.create("B")
	var last record
	require.True(t, t.Run("serving", func(t *testing.T) {
		signal(t, "ready", []endpoint{serve(t, a, da), serve(t, other, db)})
		seen := bindings{}
		for i, s := range plan {
			owner := observation(t, s.name, s.owner, 17)
			guest := observation(t, s.name, s.guest, 82)
			var after int64
			if i == 1 {
				after = last.Version
			}
			r := b.snapshot(t, a, 1, false, after)
			require.True(t, a.Valid() && other.Valid())
			require.EqualValues(t, 4, r.Kind)
			require.NoError(t, seen.check(r, owner, 17, s.tcp))
			require.NoError(t, seen.check(r, guest, 82, s.ws))
			if i == 0 {
				require.Empty(t, r.Invitees)
			} else {
				if i == 1 {
					last.Version++
					last.Invitees = []int64{91}
				}
				require.Equal(t, last, r, "unexpected persisted change at %s", s.name)
			}
			last = r
			t.Logf("ingress %s TCP17=%s WS82=%s sessions=%d epoch=1 version=%d members=17,82 invitees=%v", s.name, s.owner, s.guest, len(seen), r.Version, r.Invitees)
			signal(t, s.name+"-ok", true)
		}
		require.Len(t, seen, 6)
		wait(t, "stop")
	}))
	r, err := b.load(t.Context())
	require.NoError(t, err)
	require.Equal(t, last.State, r.State)
	require.EqualValues(t, 1, r.T.Epoch)
	require.Empty(t, r.T.Boot)
	require.Empty(t, r.T.Activation)
	t.Log("ingress Roma gRPC drained, ownership released, durable state unchanged")
}
