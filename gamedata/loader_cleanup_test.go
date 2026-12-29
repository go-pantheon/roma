package gamedata

import (
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/go-pantheon/roma/gen/gamedata/base"
	"github.com/stretchr/testify/require"
)

const (
	loaderCleanupGoodDirEnv = "ROMA_TEST_LOADER_CLEANUP_GOOD_DIR"
	loaderCleanupBadDirEnv  = "ROMA_TEST_LOADER_CLEANUP_BAD_DIR"
)

func TestLoadFailureClearsAllGlobalsSubprocess(t *testing.T) {
	t.Parallel()

	goodDir := os.Getenv(loaderCleanupGoodDirEnv)
	badDir := os.Getenv(loaderCleanupBadDirEnv)
	if goodDir == "" || badDir == "" {
		return
	}

	Load(goodDir)
	assertAllLoadedGlobalsPresent(t)

	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		Load(badDir)
	}()
	require.NotNil(t, recovered, "expected Load on bad catalog to panic")

	assertAllLoadedGlobalsCleared(t)

	Load(goodDir)
	assertAllLoadedGlobalsPresent(t)

	fmt.Printf("CLEANUP_RECOVERY_OK panic=%v\n", recovered)
}

func TestLoadFailureClearsAllGlobalsAndRecovers(t *testing.T) {
	t.Parallel()

	goodDir := copyGameDataCatalog(t)

	cases := []struct {
		name         string
		mutate       func(t *testing.T, root *os.Root)
		wantContains []string
	}{
		{
			name: "empty pack after valid load",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "prize is empty"},
		},
		{
			name: "over-max pack after valid load",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					findRowByID(t, rows, 1)["Items"] = map[string]any{"3": 101}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "pack prize for item 3 exceeds max 100"},
		},
		{
			name: "early base load failure after valid load",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				require.NoError(t, root.WriteFile("ResourcePack.json", []byte("{invalid json"), 0o600))
			},
			wantContains: []string{"ResourcePack.json"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			badDir := copyGameDataCatalog(t)
			root, err := os.OpenRoot(badDir)
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()

			tc.mutate(t, root)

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
			for _, want := range tc.wantContains {
				require.Contains(t, output, want)
			}
		})
	}
}

func assertAllLoadedGlobalsPresent(t *testing.T) {
	t.Helper()

	require.NotEmpty(t, GetHeroBaseDataList())
	require.NotNil(t, GetHeroBaseData(1))
	require.NotNil(t, GetHeroConstantData())
	require.NotEmpty(t, GetHeroLevelDataList())
	require.NotNil(t, GetHeroLevelData(1))
	require.NotEmpty(t, GetHeroSkillDataList())
	require.NotNil(t, GetHeroSkillData(101))
	require.NotNil(t, GetPropertyAttributeData())
	require.NotEmpty(t, GetPropertyFormulaDataList())
	require.NotNil(t, GetPropertyFormulaData(1))
	require.NotEmpty(t, GetRechargeProductDataList())
	require.NotNil(t, GetRechargeProductData(1))
	require.NotNil(t, GetResourceConstantData())
	require.NotNil(t, GetResourceConstantData().SteakIDData)
	require.Equal(t, int64(3), GetResourceConstantData().SteakIDData.ID)
	require.NotEmpty(t, GetResourceItemDataList())
	require.NotNil(t, GetResourceItemData(3))
	require.Equal(t, uint64(100), GetResourceItemData(3).Max())
	require.NotEmpty(t, GetResourcePackDataList())
	require.NotNil(t, GetResourcePackData(1))
	require.NotEmpty(t, GetResourceRadioDataList())
	require.NotNil(t, GetResourceRadioData(1))

	require.NotNil(t, base.HeroBaseDataBaseGens)
	require.NotNil(t, base.HeroLevelDataBaseGens)
	require.NotNil(t, base.HeroSkillDataBaseGens)
	require.NotNil(t, base.PropertyFormulaDataBaseGens)
	require.NotNil(t, base.RechargeProductDataBaseGens)
	require.NotNil(t, base.ResourceItemDataBaseGens)
	require.NotNil(t, base.ResourcePackDataBaseGens)
	require.NotNil(t, base.ResourceRadioDataBaseGens)
	require.NotNil(t, base.HeroConstantDataBaseGen)
	require.NotNil(t, base.PropertyAttributeDataBaseGen)
	require.NotNil(t, base.ResourceConstantDataBaseGen)
}

func assertAllLoadedGlobalsCleared(t *testing.T) {
	t.Helper()

	require.Empty(t, GetHeroBaseDataList())
	require.Nil(t, GetHeroBaseData(1))
	require.Nil(t, GetHeroConstantData())
	require.Empty(t, GetHeroLevelDataList())
	require.Nil(t, GetHeroLevelData(1))
	require.Empty(t, GetHeroSkillDataList())
	require.Nil(t, GetHeroSkillData(101))
	require.Nil(t, GetPropertyAttributeData())
	require.Empty(t, GetPropertyFormulaDataList())
	require.Nil(t, GetPropertyFormulaData(1))
	require.Empty(t, GetRechargeProductDataList())
	require.Nil(t, GetRechargeProductData(1))
	require.Nil(t, GetResourceConstantData())
	require.Empty(t, GetResourceItemDataList())
	require.Nil(t, GetResourceItemData(3))
	require.Empty(t, GetResourcePackDataList())
	require.Nil(t, GetResourcePackData(1))
	require.Empty(t, GetResourceRadioDataList())
	require.Nil(t, GetResourceRadioData(1))

	require.Nil(t, base.HeroBaseDataBaseGens)
	require.Nil(t, base.HeroLevelDataBaseGens)
	require.Nil(t, base.HeroSkillDataBaseGens)
	require.Nil(t, base.PropertyFormulaDataBaseGens)
	require.Nil(t, base.RechargeProductDataBaseGens)
	require.Nil(t, base.ResourceItemDataBaseGens)
	require.Nil(t, base.ResourcePackDataBaseGens)
	require.Nil(t, base.ResourceRadioDataBaseGens)
	require.Nil(t, base.HeroConstantDataBaseGen)
	require.Nil(t, base.PropertyAttributeDataBaseGen)
	require.Nil(t, base.ResourceConstantDataBaseGen)
}
