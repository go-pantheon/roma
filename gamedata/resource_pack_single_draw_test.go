package gamedata

import (
	"fmt"
	"os"
	"os/exec"
	"testing"

	resource_base "github.com/go-pantheon/roma/gen/gamedata/base/resource"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
)

func setEmptyAndOverMaxRadio1(t *testing.T, root *os.Root) {
	t.Helper()
	mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
		radio := findRowByID(t, rows, 1)
		radio["GroupItems"] = []any{map[string]any{}, map[string]any{"3": 101}}
		radio["GroupWeights"] = []any{1, 1}
		return rows
	})
}

func TestResourceLoadSingleDrawRejectsInvalidPacks(t *testing.T) {
	t.Parallel()

	defaultLoaded := fmt.Sprintf("LOADED_RESOURCES items=5 item1Max=%d item3Max=100 packs=1 pack1Max=100 radios=2", DefaultMaxAmount)

	cases := []struct {
		name   string
		mutate func(t *testing.T, root *os.Root)
	}{
		{
			name: "r44 gap empty plus 101 single-draw without groups",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				setEmptyAndOverMaxRadio1(t, root)
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"1": 1}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
		{
			name: "zero-weight valid 100 outcome does not rescue single-draw",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					radio := findRowByID(t, rows, 1)
					radio["GroupItems"] = []any{map[string]any{}, map[string]any{"3": 101}, map[string]any{"3": 100}}
					radio["GroupWeights"] = []any{1, 1, 0}
					return rows
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"1": 1}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
		{
			name: "multi-item outcome with one item over max is invalid",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					radio := findRowByID(t, rows, 1)
					radio["GroupItems"] = []any{map[string]any{}, map[string]any{"2": 1, "3": 101}}
					radio["GroupWeights"] = []any{1, 1}
					return rows
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"1": 1}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
		{
			name: "all reachable pack groups fail single-draw while zero-weight valid group is ignored",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				setEmptyAndOverMaxRadio1(t, root)
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{map[string]any{}, map[string]any{}, map[string]any{"3": 1}}
					pack["GroupRadios"] = []any{map[string]any{"1": 1}, map[string]any{"1": 1}, map[string]any{}}
					pack["GroupWeight"] = []any{1, 1, 0}
					return rows
				})
			},
		},
		{
			name: "grouped pack combining empty branch and invalid single-draw branch fails",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				setEmptyAndOverMaxRadio1(t, root)
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{map[string]any{}, map[string]any{}}
					pack["GroupRadios"] = []any{map[string]any{}, map[string]any{"1": 1}}
					pack["GroupWeight"] = []any{1, 1}
					return rows
				})
			},
		},
		{
			name: "base single-draw with empty positive-weight pack group fails",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				setEmptyAndOverMaxRadio1(t, root)
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"1": 1}
					pack["GroupItems"] = []any{map[string]any{}}
					pack["GroupRadios"] = []any{map[string]any{}}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := copyGameDataCatalog(t)
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()

			origPack, err := root.ReadFile("ResourcePack.json")
			require.NoError(t, err)
			origRadio, err := root.ReadFile("ResourceRadio.json")
			require.NoError(t, err)

			tc.mutate(t, root)

			out, err := runResourceLoadSubprocess(t, dir, false)
			require.Error(t, err, out)
			require.Contains(t, out, "ResourcePack ID=1:")
			require.Contains(t, out, "no valid single-draw outcome")
			require.NotContains(t, out, "LOADED_RESOURCES")

			require.NoError(t, root.WriteFile("ResourcePack.json", origPack, 0o600))
			require.NoError(t, root.WriteFile("ResourceRadio.json", origRadio, 0o600))
			out, err = runResourceLoadSubprocess(t, dir, false)
			require.NoError(t, err, out)
			require.Contains(t, out, defaultLoaded)
		})
	}
}

func TestResourceLoadSingleDrawAcceptsValidControls(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mutate func(t *testing.T, root *os.Root)
	}{
		{
			name: "positive-weight 100 outcome control loads",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					radio := findRowByID(t, rows, 1)
					radio["GroupItems"] = []any{map[string]any{}, map[string]any{"3": 101}, map[string]any{"3": 100}}
					radio["GroupWeights"] = []any{1, 1, 1}
					return rows
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"1": 1}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
		{
			name: "grouped pack with one failing single-draw group and one valid fixed group loads",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				setEmptyAndOverMaxRadio1(t, root)
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{map[string]any{}, map[string]any{"3": 1}}
					pack["GroupRadios"] = []any{map[string]any{"1": 1}, map[string]any{}}
					pack["GroupWeight"] = []any{1, 1}
					return rows
				})
			},
		},
		{
			name: "grouped pack with one failing single-draw radio and one valid single-draw radio loads",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				setEmptyAndOverMaxRadio1(t, root)
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					return append(rows, map[string]any{
						"ID":           99,
						"GroupItems":   []any{map[string]any{}, map[string]any{"3": 100}},
						"GroupWeights": []any{1, 1},
					})
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{map[string]any{}, map[string]any{}}
					pack["GroupRadios"] = []any{map[string]any{"1": 1}, map[string]any{"99": 1}}
					pack["GroupWeight"] = []any{1, 1}
					return rows
				})
			},
		},
		{
			name: "fixed base item plus single-draw radio loads",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				setEmptyAndOverMaxRadio1(t, root)
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{"2": 1}
					pack["Radios"] = map[string]any{"1": 1}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
		{
			name: "group fixed item rescues base single-draw radio",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				setEmptyAndOverMaxRadio1(t, root)
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"1": 1}
					pack["GroupItems"] = []any{map[string]any{}, map[string]any{"2": 1}}
					pack["GroupRadios"] = []any{map[string]any{}, map[string]any{}}
					pack["GroupWeight"] = []any{1, 1}
					return rows
				})
			},
		},
		{
			name: "base one draw plus group one draw merges to two draws and loads",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				setEmptyAndOverMaxRadio1(t, root)
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"1": 1}
					pack["GroupItems"] = []any{map[string]any{}}
					pack["GroupRadios"] = []any{map[string]any{"1": 1}}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
		{
			name: "two-draw sample without fixed items loads for runtime validation",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				setEmptyAndOverMaxRadio1(t, root)
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"1": 2}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := copyGameDataCatalog(t)
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()

			tc.mutate(t, root)

			out, err := runResourceLoadSubprocess(t, dir, false)
			require.NoError(t, err, out)
			require.Contains(t, out, "LOADED_RESOURCES items=5 ")
		})
	}
}

func TestResourceLoadSingleDrawFailureClearsBothGlobalLayers(t *testing.T) {
	t.Parallel()

	goodDir := copyGameDataCatalog(t)
	badDir := copyGameDataCatalog(t)
	root, err := os.OpenRoot(badDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()

	setEmptyAndOverMaxRadio1(t, root)
	mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
		pack := findRowByID(t, rows, 1)
		pack["Items"] = map[string]any{}
		pack["Radios"] = map[string]any{"1": 1}
		pack["GroupItems"] = []any{}
		pack["GroupRadios"] = []any{}
		pack["GroupWeight"] = []any{1}
		return rows
	})

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLoadFailureClearsAllGlobalsSubprocess$") //nolint:gosec // re-exec current test binary
	cmd.Env = append(
		os.Environ(),
		loaderCleanupGoodDirEnv+"="+goodDir,
		loaderCleanupBadDirEnv+"="+badDir,
	)
	out, err := cmd.CombinedOutput()
	output := string(out)
	require.NoError(t, err, output)
	require.Contains(t, output, "CLEANUP_RECOVERY_OK panic=")
	require.Contains(t, output, "ResourcePack ID=1:")
	require.Contains(t, output, "no valid single-draw outcome")
}

func TestRadioHasValidSingleDrawOutcomeCacheAndDuplicateItems(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()

	item3 := GetResourceItemData(3)
	require.NotNil(t, item3)
	require.Equal(t, uint64(100), item3.Max())

	// Duplicate entries for item 3 (60 + 50 = 110 > 100) within one outcome must fail.
	radio := &ResourceRadioData{
		ResourceRadioDataGen: &ResourceRadioDataGen{
			RadioDataBaseGen: &resource_base.RadioDataBaseGen{
				ID:           701,
				GroupWeights: []uint64{1, 1},
			},
			GroupItemsItemPrizesList: []*ItemPrizes{
				EmptyItemPrizes,
				NewItemPrizes(NewItemPrize(item3, 60), NewItemPrize(item3, 50)),
			},
		},
	}

	cache := make(map[int64]bool)
	valid, err := radioHasValidSingleDrawOutcome(radio, cache)
	require.NoError(t, err)
	require.False(t, valid)
	cached, ok := cache[701]
	require.True(t, ok)
	require.False(t, cached)

	// Per-load cache returns cached result without rescanning even if outcomes change.
	radio.GroupItemsItemPrizesList[1] = NewItemPrizes(NewItemPrize(item3, 100))
	valid, err = radioHasValidSingleDrawOutcome(radio, cache)
	require.NoError(t, err)
	require.False(t, valid)

	// A fresh load uses a fresh cache (not global state) and observes the valid outcome.
	freshCache := make(map[int64]bool)
	valid, err = radioHasValidSingleDrawOutcome(radio, freshCache)
	require.NoError(t, err)
	require.True(t, valid)
	require.True(t, freshCache[701])
}

func TestTwoDrawEmptyOrOverMaxAlwaysFailsAtRuntime(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()

	item3 := GetResourceItemData(3)
	require.NotNil(t, item3)

	gw, err := TryNewGroupWeights([]uint64{1, 1})
	require.NoError(t, err)
	radio := &ResourceRadioData{
		ResourceRadioDataGen: &ResourceRadioDataGen{
			RadioDataBaseGen: &resource_base.RadioDataBaseGen{
				ID:           702,
				GroupWeights: []uint64{1, 1},
			},
			GroupWeightsGroupWeights: gw,
			GroupItemsItemPrizesList: []*ItemPrizes{
				EmptyItemPrizes,
				NewItemPrizes(NewItemPrize(item3, 101)),
			},
		},
	}
	rp := NewRadioPrize(radio, 2)
	radios := &RadioPrizes{
		radios:    map[int64]*RadioPrize{702: rp},
		radioList: []*RadioPrize{rp},
	}
	packGW, err := TryNewGroupWeights([]uint64{1})
	require.NoError(t, err)
	pack := &ResourcePackData{
		ResourcePackDataGen: &ResourcePackDataGen{
			PackDataBaseGen:         &resource_base.PackDataBaseGen{ID: 702, GroupWeight: []uint64{1}},
			ItemsItemPrizes:         EmptyItemPrizes,
			RadiosRadioPrizes:       radios,
			GroupWeightGroupWeights: packGW,
		},
	}

	require.NoError(t, validatePackStaticOutcome(pack, make(map[int64]bool)))

	for _, pair := range [][2]int64{{0, 0}, {0, 1}, {1, 0}, {1, 1}} {
		step := 0
		prizes, group, drawErr := pack.draw(func(*GroupWeights) int64 {
			idx := pair[step]
			step++
			return idx
		})
		require.Nil(t, prizes)
		require.Equal(t, int64(-1), group)
		if pair == [2]int64{0, 0} {
			require.ErrorIs(t, drawErr, zerrors.ErrEmptyPrize)
		} else {
			require.ErrorContains(t, drawErr, "pack prize for item 3 exceeds max 100")
		}
	}
}
