package gamedata

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	hero_base "github.com/go-pantheon/roma/gen/gamedata/base/hero"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
)

const heroConstantLoadDirEnv = "ROMA_TEST_HERO_CONSTANT_LOAD_DIR"

func TestHeroConstantLoadSubprocess(t *testing.T) {
	t.Parallel()
	dir := os.Getenv(heroConstantLoadDirEnv)
	if dir == "" {
		return
	}

	Load(dir)
	list := GetHeroConstantData().HeroDataList
	ids := make([]int64, 0, len(list))
	for _, hero := range list {
		ids = append(ids, hero.ID)
	}
	fmt.Printf("LOADED_HERO_IDS=%v\n", ids)
}

func TestHeroConstantLoadValidAndEmpty(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		json     string
		wantLine string
	}{
		{
			name:     "default single hero",
			json:     `{"ID": 1,"Hero": [1]}`,
			wantLine: "LOADED_HERO_IDS=[1]",
		},
		{
			name:     "multiple distinct heroes",
			json:     `{"ID": 1,"Hero": [1, 2]}`,
			wantLine: "LOADED_HERO_IDS=[1 2]",
		},
		{
			name:     "empty hero list",
			json:     `{"ID": 1,"Hero": []}`,
			wantLine: "LOADED_HERO_IDS=[]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := copyGameDataWithHeroConstant(t, tc.json)
			out, err := runHeroConstantLoadSubprocess(t, dir)
			require.NoError(t, err, out)
			require.Contains(t, out, tc.wantLine)
		})
	}
}

func TestHeroConstantLoadRejectsInvalidAndDuplicate(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		json         string
		wantContains []string
	}{
		{
			name:         "unknown hero id",
			json:         `{"ID": 1,"Hero": [99999]}`,
			wantContains: []string{"HeroConstant", "99999", zerrors.ErrGameDataNotFound.Error()},
		},
		{
			name:         "valid followed by unknown hero id",
			json:         `{"ID": 1,"Hero": [1, 99999]}`,
			wantContains: []string{"HeroConstant", "99999", zerrors.ErrGameDataNotFound.Error()},
		},
		{
			name:         "zero hero id",
			json:         `{"ID": 1,"Hero": [0]}`,
			wantContains: []string{"HeroConstant", "heroID=0", zerrors.ErrGameDataNotFound.Error()},
		},
		{
			name:         "negative hero id",
			json:         `{"ID": 1,"Hero": [-1]}`,
			wantContains: []string{"HeroConstant", "heroID=-1", zerrors.ErrGameDataNotFound.Error()},
		},
		{
			name:         "duplicate hero id",
			json:         `{"ID": 1,"Hero": [1, 1]}`,
			wantContains: []string{"HeroConstant", "duplicate", "heroID=1"},
		},
		{
			name:         "non-adjacent duplicate hero id",
			json:         `{"ID": 1,"Hero": [1, 2, 1]}`,
			wantContains: []string{"HeroConstant", "duplicate", "heroID=1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := copyGameDataWithHeroConstant(t, tc.json)
			out, err := runHeroConstantLoadSubprocess(t, dir)
			require.Error(t, err, out)
			for _, want := range tc.wantContains {
				require.Contains(t, out, want)
			}
		})
	}
}

func TestHeroConstantValidate(t *testing.T) {
	t.Parallel()
	loadPrizeCatalog()

	hero1 := GetHeroBaseData(1)
	hero2 := GetHeroBaseData(2)
	require.NotNil(t, hero1)
	require.NotNil(t, hero2)
	fakeHero1 := *hero1

	newData := func(ids []int64, list []*HeroBaseData) *HeroConstantData {
		return &HeroConstantData{
			HeroConstantDataGen: &HeroConstantDataGen{
				ConstantDataBaseGen: &hero_base.ConstantDataBaseGen{
					ID:   1,
					Hero: ids,
				},
				HeroDataList: list,
			},
		}
	}

	require.NoError(t, newData(nil, nil).validate())
	require.NoError(t, newData([]int64{}, []*HeroBaseData{}).validate())
	require.NoError(t, newData([]int64{1}, []*HeroBaseData{hero1}).validate())
	require.NoError(t, newData([]int64{1, 2}, []*HeroBaseData{hero1, hero2}).validate())

	for _, nilData := range []*HeroConstantData{
		nil,
		{},
		{HeroConstantDataGen: &HeroConstantDataGen{}},
	} {
		err := nilData.validate()
		require.ErrorIs(t, err, zerrors.ErrGameDataNotFound)
		require.Contains(t, err.Error(), "HeroConstant")
	}

	err := newData([]int64{1}, nil).validate()
	require.ErrorIs(t, err, zerrors.ErrGameDataNotFound)
	require.Contains(t, err.Error(), "HeroConstant")

	err = newData([]int64{99999}, []*HeroBaseData{nil}).validate()
	require.ErrorIs(t, err, zerrors.ErrGameDataNotFound)
	require.Contains(t, err.Error(), "HeroConstant")
	require.Contains(t, err.Error(), "99999")

	err = newData([]int64{1}, []*HeroBaseData{&fakeHero1}).validate()
	require.ErrorIs(t, err, zerrors.ErrGameDataNotFound)
	require.Contains(t, err.Error(), "HeroConstant")
	require.Contains(t, err.Error(), "heroID=1")

	err = newData([]int64{1}, []*HeroBaseData{hero2}).validate()
	require.ErrorIs(t, err, zerrors.ErrGameDataNotFound)
	require.Contains(t, err.Error(), "HeroConstant")
	require.Contains(t, err.Error(), "heroID=1")

	err = newData([]int64{1, 1}, []*HeroBaseData{hero1, hero1}).validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "HeroConstant")
	require.Contains(t, err.Error(), "duplicate")
	require.Contains(t, err.Error(), "heroID=1")
}

func copyGameDataWithHeroConstant(t *testing.T, heroConstantJSON string) string {
	t.Helper()
	srcDir := filepath.Join("..", "gen", "gamedata", "json")
	dstDir := t.TempDir()
	require.NoError(t, os.CopyFS(dstDir, os.DirFS(srcDir)))
	require.NoError(t, os.WriteFile(filepath.Join(dstDir, "HeroConstant.json"), []byte(heroConstantJSON), 0o600))
	return dstDir
}

func runHeroConstantLoadSubprocess(t *testing.T, dir string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHeroConstantLoadSubprocess$") //nolint:gosec // re-exec current test binary
	cmd.Env = append(os.Environ(), heroConstantLoadDirEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
