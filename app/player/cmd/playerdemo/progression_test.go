package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/roma/gamedata"
	hero_base "github.com/go-pantheon/roma/gen/gamedata/base/hero"
	resource_base "github.com/go-pantheon/roma/gen/gamedata/base/resource"
	"github.com/stretchr/testify/require"
)

const progressionEntryEnv = "ROMA_TEST_PROGRESSION_MODE"

func TestCheckProgressionCLI(t *testing.T) {
	t.Parallel()
	if mode := os.Getenv(progressionEntryEnv); mode != "" {
		os.Args = []string{"roma-player", mode}
		main()
		os.Exit(0)
	}

	dir := t.TempDir()
	exe, err := os.Executable()
	require.NoError(t, err)
	bin := filepath.Join(dir, "roma-player")
	require.NoError(t, os.Link(exe, bin))

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	invoke := func(mode string) (string, string, error) {
		cmd := exec.CommandContext(ctx, bin, "-test.run=^TestCheckProgressionCLI$") //nolint:gosec // re-exec current test binary
		cmd.Env = append(os.Environ(), progressionEntryEnv+"="+mode)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		return stdout.String(), stderr.String(), runErr
	}

	// Missing catalog must exit non-zero without reporting 0 warnings.
	stdout, stderr, err := invoke("--check-progression")
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "catalog")
	require.NotContains(t, stderr, "panic:")

	catalogDir := filepath.Join(dir, "catalog")
	require.NoError(t, os.CopyFS(catalogDir, os.DirFS(sourceCatalog)))
	root, err := os.OpenRoot(catalogDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()

	origItems, err := root.ReadFile("ResourceItem.json")
	require.NoError(t, err)

	setItem3Max := func(maxVal uint64) {
		t.Helper()
		var rows []map[string]any
		require.NoError(t, json.Unmarshal(origItems, &rows))
		for _, row := range rows {
			if id, ok := row["ID"].(float64); ok && int64(id) == 3 {
				row["Max"] = maxVal
			}
		}
		data, marshalErr := json.Marshal(rows)
		require.NoError(t, marshalErr)
		require.NoError(t, root.WriteFile("ResourceItem.json", data, 0o600))
	}

	// Original catalog: 0 warnings, exit 0.
	stdout, _, err = invoke("--check-progression")
	require.NoError(t, err)
	require.Equal(t, "PROGRESSION WARNINGS 0\n", stdout)

	// Max=19: both heroes at levels 2 and 3 (4 warnings), exit 0.
	setItem3Max(19)
	stdout, _, err = invoke("--check-progression")
	require.NoError(t, err)
	require.Equal(t, strings.Join([]string{
		"升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19",
		"升级材料上限不足 hero=1 from=2 to=3 item=3 need=50 max=19",
		"升级材料上限不足 hero=2 from=1 to=2 item=3 need=20 max=19",
		"升级材料上限不足 hero=2 from=2 to=3 item=3 need=50 max=19",
		"PROGRESSION WARNINGS 4",
	}, "\n")+"\n", stdout)

	// Max=20: both heroes at level 3 only (2 warnings), exit 0.
	setItem3Max(20)
	stdout, _, err = invoke("--check-progression")
	require.NoError(t, err)
	require.Equal(t, strings.Join([]string{
		"升级材料上限不足 hero=1 from=2 to=3 item=3 need=50 max=20",
		"升级材料上限不足 hero=2 from=2 to=3 item=3 need=50 max=20",
		"PROGRESSION WARNINGS 2",
	}, "\n")+"\n", stdout)

	// Max=50 and Max=0 (default MaxInt64): 0 warnings, exit 0.
	for _, limit := range []uint64{50, 0} {
		setItem3Max(limit)
		stdout, _, err = invoke("--check-progression")
		require.NoError(t, err)
		require.Equal(t, "PROGRESSION WARNINGS 0\n", stdout)
	}

	// Max=11: still loadable by --admin, and diagnosed with 4 warnings by --check-progression.
	setItem3Max(11)
	stdout, _, err = invoke("--check-progression")
	require.NoError(t, err)
	require.Equal(t, strings.Join([]string{
		"升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=11",
		"升级材料上限不足 hero=1 from=2 to=3 item=3 need=50 max=11",
		"升级材料上限不足 hero=2 from=1 to=2 item=3 need=20 max=11",
		"升级材料上限不足 hero=2 from=2 to=3 item=3 need=50 max=11",
		"PROGRESSION WARNINGS 4",
	}, "\n")+"\n", stdout)
	stdout, stderr, err = invoke("--admin")
	require.NoError(t, err, stderr)
	require.Contains(t, stdout, "\nADMIN OK\n")

	// Corrupt catalog must exit non-zero and must not falsely output 0 warnings.
	require.NoError(t, root.WriteFile("ResourceItem.json", []byte("{bad json"), 0o600))
	stdout, stderr, err = invoke("--check-progression")
	require.Error(t, err)
	require.Empty(t, stdout)
	require.NotEmpty(t, stderr)
	require.NotContains(t, stderr, "panic:")

	// Restoring original catalog recovers --check-progression, --unlock, and --inventory.
	require.NoError(t, root.WriteFile("ResourceItem.json", origItems, 0o600))
	stdout, _, err = invoke("--check-progression")
	require.NoError(t, err)
	require.Equal(t, "PROGRESSION WARNINGS 0\n", stdout)

	stdout, stderr, err = invoke("--unlock")
	require.NoError(t, err, stderr)
	require.Contains(t, stdout, "\nUNLOCKED 17 2\n")

	stdout, stderr, err = invoke("--inventory")
	require.NoError(t, err, stderr)
	require.Contains(t, stdout, "\nINVENTORY OK\n")
}

type failWriter struct {
	err error
}

func (w failWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestCheckProgressionRejectsMixedArgsAndWriteFailure(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"--check-progression", "--admin"},
		{"--admin", "--check-progression"},
		{"--check-progression", "extra"},
	} {
		var out bytes.Buffer
		require.Error(t, run(t.Context(), args, strings.NewReader(""), &out, io.Discard))
		require.Empty(t, out.String())
	}

	writeErr := errors.New("broken pipe")
	require.ErrorIs(t, writeProgressionWarnings(failWriter{err: writeErr}, nil), writeErr)
	require.ErrorIs(t, writeProgressionWarnings(failWriter{err: writeErr}, []progressionWarning{
		{heroID: 1, fromLvl: 1, toLvl: 2, itemID: 3, need: 20, limit: 19},
	}), writeErr)
}

func TestCollectProgressionWarningsEdgeCases(t *testing.T) {
	t.Parallel()

	makeItem := func(id int64, maxVal uint64) *gamedata.ResourceItemData {
		return &gamedata.ResourceItemData{
			ResourceItemDataGen: &gamedata.ResourceItemDataGen{
				ItemDataBaseGen: &resource_base.ItemDataBaseGen{
					ID:  id,
					Max: maxVal,
				},
			},
		}
	}

	itemDefaultZero := makeItem(10, 0)             // effective Max = math.MaxInt64
	itemCappedUint := makeItem(11, math.MaxUint64) // effective Max = math.MaxInt64
	itemSmallA := makeItem(3, 19)                  // effective Max = 19
	itemSmallB := makeItem(8, 5)                   // effective Max = 5
	itemJustEnough := makeItem(9, 20)              // effective Max = 20
	overCap := uint64(math.MaxInt64) + 1           // > math.MaxInt64

	lvl1Cost := gamedata.NewCosts(gamedata.NewItemCost(itemSmallA, 99))
	lvl2Cost := gamedata.NewCosts(
		gamedata.NewItemCost(itemSmallB, 6),
		gamedata.NewItemCost(itemSmallA, 20),
		gamedata.NewItemCost(itemJustEnough, 20),
	)
	lvl3Cost := gamedata.NewCosts(
		gamedata.NewItemCost(itemCappedUint, overCap),
		gamedata.NewItemCost(itemDefaultZero, math.MaxInt64),
		gamedata.NewItemCost(itemDefaultZero, overCap),
		gamedata.NewItemCost(itemCappedUint, math.MaxInt64),
	)
	lvl4Empty := gamedata.NewCosts()

	// Unsorted level rows and unsorted multi-item costs.
	sharedTable := &gamedata.HeroLevelData{
		HeroLevelDataGen: &gamedata.HeroLevelDataGen{
			LevelDataBaseGen: &hero_base.LevelDataBaseGen{ID: 1},
			SubDataList: []*gamedata.HeroLevelSubDataGen{
				{
					LevelSubDataBaseGen: &hero_base.LevelSubDataBaseGen{Level: 4},
					CostCosts:           lvl4Empty,
				},
				{
					LevelSubDataBaseGen: &hero_base.LevelSubDataBaseGen{Level: 3},
					CostCosts:           lvl3Cost,
				},
				{
					LevelSubDataBaseGen: &hero_base.LevelSubDataBaseGen{Level: 5},
					CostCosts:           nil,
				},
				{
					LevelSubDataBaseGen: &hero_base.LevelSubDataBaseGen{Level: 1},
					CostCosts:           lvl1Cost,
				},
				{
					LevelSubDataBaseGen: &hero_base.LevelSubDataBaseGen{Level: 2},
					CostCosts:           lvl2Cost,
				},
			},
		},
	}

	// Unsorted heroes:
	// - Hero 5 starts at level 2 (must skip levels 1 and 2, still check level 3).
	// - Hero 2 starts at level 1 (must skip level 1, report both level 2 and level 3 on shared table).
	heroes := []*gamedata.HeroBaseData{
		{
			HeroBaseDataGen: &gamedata.HeroBaseDataGen{
				BaseDataBaseGen: &hero_base.BaseDataBaseGen{ID: 5, Level: 2},
				LevelData:       sharedTable,
			},
		},
		{
			HeroBaseDataGen: &gamedata.HeroBaseDataGen{
				BaseDataBaseGen: &hero_base.BaseDataBaseGen{ID: 2, Level: 1},
				LevelData:       sharedTable,
			},
		},
	}

	// Snapshot original ItemList order to verify no in-place mutation.
	origLvl2IDs := []int64{
		lvl2Cost.ItemList()[0].Data().ID,
		lvl2Cost.ItemList()[1].Data().ID,
		lvl2Cost.ItemList()[2].Data().ID,
	}

	warnings := collectProgressionWarnings(heroes)
	require.Equal(t, []progressionWarning{
		{heroID: 2, fromLvl: 1, toLvl: 2, itemID: 3, need: 20, limit: 19},
		{heroID: 2, fromLvl: 1, toLvl: 2, itemID: 8, need: 6, limit: 5},
		{heroID: 2, fromLvl: 2, toLvl: 3, itemID: 10, need: overCap, limit: math.MaxInt64},
		{heroID: 2, fromLvl: 2, toLvl: 3, itemID: 11, need: overCap, limit: math.MaxInt64},
		{heroID: 5, fromLvl: 2, toLvl: 3, itemID: 10, need: overCap, limit: math.MaxInt64},
		{heroID: 5, fromLvl: 2, toLvl: 3, itemID: 11, need: overCap, limit: math.MaxInt64},
	}, warnings)

	// Confirm ItemList order was NOT mutated in place.
	require.Equal(t, origLvl2IDs, []int64{
		lvl2Cost.ItemList()[0].Data().ID,
		lvl2Cost.ItemList()[1].Data().ID,
		lvl2Cost.ItemList()[2].Data().ID,
	})
}
