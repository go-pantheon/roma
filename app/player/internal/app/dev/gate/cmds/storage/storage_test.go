package storage_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/biz"
	cmdsstorage "github.com/go-pantheon/roma/app/player/internal/app/dev/gate/cmds/storage"
	"github.com/go-pantheon/roma/app/player/internal/app/dev/gate/service"
	storagedomain "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	userdomain "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var loadCatalog = sync.OnceFunc(func() { gamedata.Load("../../../../../../../../gen/gamedata/json") })

type cmdTestNode struct{ retired atomic.Bool }

func (*cmdTestNode) BootID() string                                { return "dev-storage" }
func (n *cmdTestNode) Valid() bool                                 { return !n.retired.Load() }
func (n *cmdTestNode) Retire()                                     { n.retired.Store(true) }
func (n *cmdTestNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

type cmdPlayerRow struct {
	raw   bson.Raw
	token ownership.Token
}

func (r *cmdPlayerRow) Acquire(_ context.Context, _ int64, _ bson.M) (ownership.Token, bson.Raw, error) {
	r.token.Epoch++
	r.token.BootID = "dev-storage"
	r.token.ActivationID = "active"
	return r.token, r.raw, nil
}

func (r *cmdPlayerRow) Valid(token ownership.Token) bool {
	return r.token == token && token.BootID != ""
}

func (r *cmdPlayerRow) Save(_ context.Context, id int64, token ownership.Token, version int64, set bson.M) error {
	if !r.Valid(token) || r.raw.Lookup("version").Int64() != version {
		return ownership.ErrFenced
	}
	doc := bson.M{"id": id, "version": version + 1}
	maps.Copy(doc, set)
	raw, err := bson.Marshal(doc)
	if err == nil {
		r.raw = raw
	}
	return err
}

func (r *cmdPlayerRow) Release(_ context.Context, _ int64, token ownership.Token, version int64) error {
	if !r.Valid(token) || r.raw.Lookup("version").Int64() != version {
		return ownership.ErrFenced
	}
	r.token.BootID = ""
	return nil
}

type recordedPush struct {
	mod int32
	seq int32
	obj int64
	msg proto.Message
}

type recordingResponder struct {
	mu     sync.Mutex
	pushes []recordedPush
}

func (r *recordingResponder) Push(mod, seq int32, obj int64, body proto.Message) error {
	r.mu.Lock()
	r.pushes = append(r.pushes, recordedPush{mod: mod, seq: seq, obj: obj, msg: body})
	r.mu.Unlock()
	return nil
}

func (*recordingResponder) Reply(xnet.TunnelMessage) error { return nil }

func (r *recordingResponder) snapshot() []recordedPush {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pushes)
}

func slogDiscard() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newCmdHarness(t *testing.T, storage bson.M) (*core.Manager, *cmdPlayerRow, *biz.DevUseCase, climsg.DevServiceServer) {
	t.Helper()
	loadCatalog()
	doc, err := core.EncodePlayerSnapshot(userobj.NewUser(17), new(dbv1.UserProto))
	require.NoError(t, err)
	doc["id"], doc["sid"], doc["version"] = int64(17), int64(5), int64(1)
	fields := bson.M{"items": bson.M{}, "packs": bson.M{}, "recovery_infos": bson.M{}}
	maps.Copy(fields, storage)
	doc["modules"].(bson.M)["storage"] = bson.M{"storage": fields}
	raw, err := bson.Marshal(doc)
	require.NoError(t, err)

	row := &cmdPlayerRow{raw: raw}
	logger := slogDiscard()
	mgr, stop := core.NewManager(logger, &cmdTestNode{}, userdomain.NewUserDomain(row), nil)
	t.Cleanup(stop)

	uc := biz.NewDevUseCase(mgr, logger)
	storageDo := storagedomain.NewStorageDomain(logger)
	cmdsstorage.NewAddItemCommander(uc, storageDo)
	cmdsstorage.NewAddPackCommander(uc, storageDo)
	cmdsstorage.NewSubItemCommander(uc, storageDo)
	cmdsstorage.NewSubPackCommander(uc, storageDo)
	svc := service.NewDevService(logger, uc, nil)

	return mgr, row, uc, svc
}

func snapshotBalances(t *testing.T, mgr *core.Manager) (items, packs map[int64]uint64) {
	t.Helper()
	err := mgr.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		st := c.(core.Context).User().Storage().EncodeClient()
		items = maps.Clone(st.Items)
		packs = maps.Clone(st.Packs)
		return nil
	})
	require.NoError(t, err)
	return items, packs
}

type commandStep struct {
	name, amount string
	failure      error
	items, packs uint64
}

func runSteps(ctx core.Context, execute func(*climsg.CSDevExecute) (*climsg.SCDevExecute, error), steps ...commandStep) error {
	for _, step := range steps {
		sc, err := execute(&climsg.CSDevExecute{Mod: cmdsstorage.Mod, Cmd: step.name, Args: map[string]string{"ItemID": "1", "Amount": step.amount}})
		if err != nil {
			return err
		}
		if sc == nil {
			return fmt.Errorf("%s: missing result", step.name)
		}
		if step.failure == nil {
			if sc.Code != climsg.SCDevExecute_Succeeded {
				return fmt.Errorf("%s %s failed: %v", step.name, step.amount, sc)
			}
		} else if sc.Code == climsg.SCDevExecute_Succeeded || !strings.Contains(sc.Message, step.failure.Error()) {
			return fmt.Errorf("%s %s: expected %s, got %v", step.name, step.amount, step.failure.Error(), sc)
		}
		st := ctx.User().Storage().EncodeClient()
		_, itemExists := st.Items[1]
		_, packExists := st.Packs[1]
		if !itemExists || st.Items[1] != step.items || packExists != (step.packs > 0) || st.Packs[1] != step.packs {
			return fmt.Errorf("%s %s unexpected items %v packs %v", step.name, step.amount, st.Items, st.Packs)
		}
	}
	return nil
}

//nolint:paralleltest // mutates process-wide profile state
func TestDevServiceEnvRestrictionAndRoundTrip(t *testing.T) {
	defer profile.Init(profile.ServiceName(), profile.Profile(), profile.Color(), profile.Zone(), profile.Version(), profile.NodeName())

	mgr, row, _, svc := newCmdHarness(t, bson.M{})

	profile.Init("player", "prod", "blue", 0, "", "")
	var prodErr error
	err := mgr.ExecuteEvent(t.Context(), 17, func(c life.Context) error {
		_, prodErr = svc.DevExecute(c.(core.Context), &climsg.CSDevExecute{
			Mod:  cmdsstorage.Mod,
			Cmd:  "Add Item",
			Args: map[string]string{cmdsstorage.AddItemArgItemId: "1", cmdsstorage.AddItemArgAmount: "7"},
		})
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, codes.PermissionDenied, status.Code(prodErr))
	require.Equal(t, int64(1), row.raw.Lookup("version").Int64())

	profile.Init("player", profile.ProfileDev, "blue", 0, "", "")
	responder := new(recordingResponder)
	err = mgr.Execute(t.Context(), 17, responder, func(c life.Context) error {
		return runSteps(c.(core.Context), func(req *climsg.CSDevExecute) (*climsg.SCDevExecute, error) { return svc.DevExecute(c, req) },
			commandStep{"Add Item", "7", nil, 7, 0},
			commandStep{"Add Pack", "5", nil, 7, 5},
			commandStep{"Sub Pack", "6", zerrors.ErrCostInsufficient, 7, 5},
			commandStep{"Sub Pack", "2", nil, 7, 3},
			commandStep{"Sub Pack", "3", nil, 7, 0},
			commandStep{"Sub Pack", "1", zerrors.ErrGameDataNotFound, 7, 0},
			commandStep{"Sub Item", "8", zerrors.ErrCostInsufficient, 7, 0},
			commandStep{"Sub Item", "18446744073709551615", zerrors.ErrCostInsufficient, 7, 0},
			commandStep{"Sub Item", "7", nil, 0, 0},
		)
	})
	require.NoError(t, err)

	pushes := responder.snapshot()
	require.Len(t, pushes, 5)
	for _, p := range pushes {
		require.Equal(t, int32(climod.ModuleID_Storage), p.mod)
		require.Equal(t, int32(cliseq.StorageSeq_PushItemUpdated), p.seq)
	}
	subPackPartial, ok := pushes[2].msg.(*climsg.SCPushItemUpdated)
	require.True(t, ok)
	require.Empty(t, subPackPartial.Items)
	require.Equal(t, map[int64]uint64{1: 3}, subPackPartial.Packs)

	subPackDeplete, ok := pushes[3].msg.(*climsg.SCPushItemUpdated)
	require.True(t, ok)
	require.Empty(t, subPackDeplete.Items)
	require.Equal(t, map[int64]uint64{1: 0}, subPackDeplete.Packs)

	subItemDeplete, ok := pushes[4].msg.(*climsg.SCPushItemUpdated)
	require.True(t, ok)
	require.Equal(t, map[int64]uint64{1: 0}, subItemDeplete.Items)
	require.Empty(t, subItemDeplete.Packs)

	require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
	reloadItems, reloadPacks := snapshotBalances(t, mgr)
	require.Equal(t, map[int64]uint64{1: 0}, reloadItems)
	require.Empty(t, reloadPacks)
}

func TestStorageCommandMetadata(t *testing.T) {
	t.Parallel()
	_, _, uc, _ := newCmdHarness(t, bson.M{})

	list, err := uc.List(nil)
	require.NoError(t, err)
	require.Len(t, list.Commands, 4)

	want := []struct {
		name      string
		idKey     string
		amountKey string
	}{
		{name: "Add Item", idKey: cmdsstorage.AddItemArgItemId, amountKey: cmdsstorage.AddItemArgAmount},
		{name: "Add Pack", idKey: cmdsstorage.AddPackArgItemId, amountKey: cmdsstorage.AddPackArgAmount},
		{name: "Sub Item", idKey: cmdsstorage.SubItemArgItemId, amountKey: cmdsstorage.SubItemArgAmount},
		{name: "Sub Pack", idKey: cmdsstorage.SubPackArgItemId, amountKey: cmdsstorage.SubPackArgAmount},
	}

	for i, w := range want {
		cmd := list.Commands[i]
		require.Equal(t, cmdsstorage.Mod, cmd.Mod)
		require.Equal(t, w.name, cmd.Name)
		require.Len(t, cmd.Args, 2)
		require.Equal(t, w.idKey, cmd.Args[0].Key)
		require.Equal(t, "1", cmd.Args[0].Def)
		require.Equal(t, w.amountKey, cmd.Args[1].Key)
		require.Equal(t, "1", cmd.Args[1].Def)
	}
}

func TestStorageCommandsRejectInvalidArgs(t *testing.T) {
	t.Parallel()

	invalidCases := []struct {
		name string
		args map[string]string
	}{
		{name: "nil_args", args: nil},
		{name: "missing_id", args: map[string]string{"Amount": "1"}},
		{name: "missing_amount", args: map[string]string{"ItemID": "1"}},
		{name: "empty_id", args: map[string]string{"ItemID": "", "Amount": "1"}},
		{name: "empty_amount", args: map[string]string{"ItemID": "1", "Amount": ""}},
		{name: "zero_id", args: map[string]string{"ItemID": "0", "Amount": "1"}},
		{name: "negative_id", args: map[string]string{"ItemID": "-1", "Amount": "1"}},
		{name: "min_int64_id", args: map[string]string{"ItemID": "-9223372036854775808", "Amount": "1"}},
		{name: "overflow_int64_id", args: map[string]string{"ItemID": "9223372036854775808", "Amount": "1"}},
		{name: "non_numeric_id", args: map[string]string{"ItemID": "abc", "Amount": "1"}},
		{name: "whitespace_id", args: map[string]string{"ItemID": " 1 ", "Amount": "1"}},
		{name: "unknown_id", args: map[string]string{"ItemID": "999999", "Amount": "1"}},
		{name: "max_int64_unknown_id", args: map[string]string{"ItemID": "9223372036854775807", "Amount": "1"}},
		{name: "zero_amount", args: map[string]string{"ItemID": "1", "Amount": "0"}},
		{name: "negative_amount", args: map[string]string{"ItemID": "1", "Amount": "-1"}},
		{name: "plus_amount", args: map[string]string{"ItemID": "1", "Amount": "+1"}},
		{name: "overflow_uint64_amount", args: map[string]string{"ItemID": "1", "Amount": "18446744073709551616"}},
		{name: "non_numeric_amount", args: map[string]string{"ItemID": "1", "Amount": "xyz"}},
		{name: "whitespace_amount", args: map[string]string{"ItemID": "1", "Amount": " 1 "}},
	}

	for _, cmdName := range []string{"Add Item", "Add Pack", "Sub Item", "Sub Pack"} {
		t.Run(cmdName, func(t *testing.T) {
			t.Parallel()
			cases := slices.Clone(invalidCases)
			if cmdName == "Add Pack" || cmdName == "Sub Pack" {
				// ID 2 exists as an item, not a pack.
				cases = append(cases, struct {
					name string
					args map[string]string
				}{name: "item_only_id_rejected_for_pack", args: map[string]string{"ItemID": "2", "Amount": "1"}})
			}

			mgr, row, uc, _ := newCmdHarness(t, bson.M{
				"items": bson.M{"1": int64(10)},
				"packs": bson.M{"1": int64(10)},
			})
			responder := new(recordingResponder)

			err := mgr.Execute(t.Context(), 17, responder, func(c life.Context) error {
				ctx := c.(core.Context)
				for _, tc := range cases {
					sc, execErr := uc.Execute(ctx, cmdsstorage.Mod, cmdName, tc.args)
					if execErr != nil {
						return execErr
					}
					if sc == nil || sc.Code != climsg.SCDevExecute_ErrArgFormat || sc.Message == "" {
						return fmt.Errorf("%s: expected format error, got %v", tc.name, sc)
					}
				}
				if dirty, _ := ctx.Changes(); dirty {
					return fmt.Errorf("%s mutated state", cmdName)
				}
				return nil
			})
			require.NoError(t, err)
			require.Empty(t, responder.snapshot())
			require.Equal(t, int64(1), row.raw.Lookup("version").Int64())

			reloadItems, reloadPacks := snapshotBalances(t, mgr)
			require.Equal(t, map[int64]uint64{1: 10}, reloadItems)
			require.Equal(t, map[int64]uint64{1: 10}, reloadPacks)
		})
	}
}

func TestSubPackCommandOverMaxSnapshotAndBoundaries(t *testing.T) {
	t.Parallel()

	mgr, row, uc, _ := newCmdHarness(t, bson.M{
		"items": bson.M{"1": int64(4)},
		"packs": bson.M{"1": int64(150)},
	})
	responder := new(recordingResponder)

	err := mgr.Execute(t.Context(), 17, responder, func(c life.Context) error {
		ctx := c.(core.Context)
		return runSteps(ctx, func(req *climsg.CSDevExecute) (*climsg.SCDevExecute, error) {
			return uc.Execute(ctx, req.Mod, req.Cmd, req.Args)
		},
			commandStep{"Sub Pack", "151", zerrors.ErrCostInsufficient, 4, 150},
			commandStep{"Sub Pack", "50", nil, 4, 100},
			commandStep{"Sub Pack", "100", nil, 4, 0},
		)
	})
	require.NoError(t, err)

	pushes := responder.snapshot()
	require.Len(t, pushes, 2)
	first, ok := pushes[0].msg.(*climsg.SCPushItemUpdated)
	require.True(t, ok)
	require.Empty(t, first.Items)
	require.Equal(t, map[int64]uint64{1: 100}, first.Packs)
	second, ok := pushes[1].msg.(*climsg.SCPushItemUpdated)
	require.True(t, ok)
	require.Empty(t, second.Items)
	require.Equal(t, map[int64]uint64{1: 0}, second.Packs)

	require.Equal(t, int64(2), row.raw.Lookup("version").Int64())
	reloadItems, reloadPacks := snapshotBalances(t, mgr)
	require.Equal(t, map[int64]uint64{1: 4}, reloadItems)
	require.Empty(t, reloadPacks)
}
