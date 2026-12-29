package biz

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/go-pantheon/roma/app/player/internal/app/internal/logtest"
	"github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	storageobj "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain/object"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/sli"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const (
	usePackSubprocessDirEnv = "ROMA_TEST_USE_PACK_LOG_DIR"
	storageCtxMarker        = "CTX_IDENTITY_STORAGE_MARKER"
)

var loadStorageBizCatalog = sync.OnceFunc(func() { gamedata.Load("../../../../../../../gen/gamedata/json") })

type storageBizTestContext struct {
	life.Context
	player *userobj.User
}

func newStorageBizTestContext(t *testing.T, uid int64) *storageBizTestContext {
	t.Helper()
	base := logtest.WithIdentityMarker(t.Context(), storageCtxMarker)
	return &storageBizTestContext{
		Context: life.NewContext(base, new(life.Worker), nil),
		player:  userobj.NewUser(uid),
	}
}

func (c *storageBizTestContext) User() *userobj.User                                   { return c.player }
func (c *storageBizTestContext) UID() int64                                            { return c.player.ID }
func (c *storageBizTestContext) EmitEvent(life.WorkerEventType, ...life.WithArg) error { return nil }
func (c *storageBizTestContext) Push(int32, int32, int64, proto.Message) error         { return nil }

func TestUsePackFailureLogRedactedAndPreservesReply(t *testing.T) {
	t.Parallel()
	loadStorageBizCatalog()

	const testUID int64 = 991701
	capture := logtest.NewCapture()
	logger := capture.Logger()
	uc := &StorageUseCase{
		log: logger.With("module", "player/storage/gate/biz"),
		do:  domain.NewStorageDomain(logger),
	}

	ctx := newStorageBizTestContext(t, testUID)
	packData := gamedata.GetResourcePackData(1)
	require.NotNil(t, packData)
	// Exceeding pack Max (100) triggers a real UsePack default-branch error with stack trace and amounts.
	ctx.player.Storage().Packs[1] = storageobj.NewPackInfo(packData, packData.Max()+1)

	sc, err := uc.UsePack(ctx, &climsg.CSUsePack{Id: 1})
	require.NoError(t, err)
	require.Equal(t, int64(1), sc.Id)
	require.Equal(t, climsg.SCUsePack_ErrUnspecified, sc.Code)
	require.Equal(t, packData.Max()+1, ctx.player.Storage().Packs[1].Amount())
	dirty, immediate := ctx.Changes()
	require.False(t, dirty)
	require.False(t, immediate)

	recs, raw := capture.Snapshot()
	require.Len(t, recs, 1, "raw logs:\n%s", raw)
	logtest.AssertSummary(t, recs[0], raw, slog.LevelError, "use pack failed", "player/storage/gate/biz", sli.ErrorOther)
	logtest.AssertNoForbidden(t, raw,
		"991701",
		storageCtxMarker,
		"exceeds max",
		"storage pack",
		"101",
		"goroutine ",
		"storage.go:",
		`"uid"`,
		`"error"`,
	)

	// Neighbor checks: unknown pack, missing pack, and valid open emit no error logs.
	sc, err = uc.UsePack(ctx, &climsg.CSUsePack{Id: 99999})
	require.NoError(t, err)
	require.Equal(t, climsg.SCUsePack_ErrPackNotExist, sc.Code)

	delete(ctx.player.Storage().Packs, 1)
	sc, err = uc.UsePack(ctx, &climsg.CSUsePack{Id: 1})
	require.NoError(t, err)
	require.Equal(t, climsg.SCUsePack_ErrPackNotExist, sc.Code)

	ctx.player.Storage().Packs[1] = storageobj.NewPackInfo(packData, 1)
	sc, err = uc.UsePack(ctx, &climsg.CSUsePack{Id: 1})
	require.NoError(t, err)
	require.Equal(t, climsg.SCUsePack_Succeeded, sc.Code)

	afterRecs, afterRaw := capture.Snapshot()
	require.Len(t, afterRecs, 1, "unexpected extra logs on neighbor paths:\n%s", afterRaw)
}

func TestUsePackTwoDrawSampleSubprocess(t *testing.T) {
	t.Parallel()
	dir := os.Getenv(usePackSubprocessDirEnv)
	if dir == "" {
		return
	}

	gamedata.Load(dir)
	const testUID int64 = 991711
	capture := logtest.NewCapture()
	logger := capture.Logger()
	uc := &StorageUseCase{
		log: logger.With("module", "player/storage/gate/biz"),
		do:  domain.NewStorageDomain(logger),
	}

	ctx := newStorageBizTestContext(t, testUID)
	packData := gamedata.GetResourcePackData(1)
	require.NotNil(t, packData)
	ctx.player.Storage().Packs[1] = storageobj.NewPackInfo(packData, 1)

	sc, err := uc.UsePack(ctx, &climsg.CSUsePack{Id: 1})
	require.NoError(t, err)
	require.Equal(t, climsg.SCUsePack_ErrUnspecified, sc.Code)
	require.Equal(t, uint64(1), ctx.player.Storage().Packs[1].Amount())

	recs, raw := capture.Snapshot()
	require.Len(t, recs, 1, "raw logs:\n%s", raw)
	logtest.AssertSummary(t, recs[0], raw, slog.LevelError, "use pack failed", "player/storage/gate/biz", "")
	logtest.AssertNoForbidden(t, raw,
		"991711",
		storageCtxMarker,
		"prize is empty",
		"exceeds max",
		"101",
		"202",
		"goroutine ",
		"resource_pack.go",
		`"uid"`,
		`"error"`,
	)
	fmt.Printf("SUBPROCESS_USE_PACK_OK=%s\n", raw)
}

func TestUsePackTwoDrawSampleLog(t *testing.T) {
	t.Parallel()

	srcDir := filepath.Join("..", "..", "..", "..", "..", "..", "..", "gen", "gamedata", "json")
	dstDir := t.TempDir()
	require.NoError(t, os.CopyFS(dstDir, os.DirFS(srcDir)))

	root, err := os.OpenRoot(dstDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()

	mutate := func(file string, fn func(rows []map[string]any)) {
		raw, readErr := root.ReadFile(file)
		require.NoError(t, readErr)
		rows := make([]map[string]any, 0, 1)
		require.NoError(t, json.Unmarshal(raw, &rows))
		fn(rows)
		encoded, marshalErr := json.Marshal(rows)
		require.NoError(t, marshalErr)
		require.NoError(t, root.WriteFile(file, encoded, 0o600))
	}

	// R46 rejects the single-draw all-invalid sample (Radios: {"1": 1}) at startup in gamedata.Load.
	// Use count 2 with no fixed items and the same radio outcomes ({}, {"3": 101}) so startup load
	// succeeds while every 2-draw runtime outcome deterministically fails with empty prize or max
	// overflow (ErrUnspecified), keeping runtime redaction logging covered.
	mutate("ResourcePack.json", func(rows []map[string]any) {
		rows[0]["Items"] = map[string]any{}
		rows[0]["Radios"] = map[string]any{"1": 2}
		rows[0]["GroupItems"] = []any{}
		rows[0]["GroupRadios"] = []any{}
		rows[0]["GroupWeight"] = []any{1}
	})
	mutate("ResourceRadio.json", func(rows []map[string]any) {
		rows[0]["GroupItems"] = []any{map[string]any{}, map[string]any{"3": 101}}
		rows[0]["GroupWeights"] = []any{1, 1}
	})

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUsePackTwoDrawSampleSubprocess$") //nolint:gosec // re-exec current test binary
	cmd.Env = append(os.Environ(), usePackSubprocessDirEnv+"="+dstDir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "SUBPROCESS_USE_PACK_OK=")
}
