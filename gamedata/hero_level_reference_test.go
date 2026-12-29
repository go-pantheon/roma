package gamedata

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHeroLevelReferences(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, table, body, want string }{
		{"missing table", "HeroLevel", `[{"ID":99999,"SubDatas":[{"Level":1}]}]`, "heroID=1"},
		{"other hero", "HeroBase", `[{"ID":1,"Level":1},{"ID":2,"Level":99999}]`, "heroID=2"},
		{"shadowed base", "HeroBase", `[{"ID":1,"Level":1},{"ID":1,"Level":1}]`, "HeroBase"},
		{"shadowed table", "HeroLevel", `[{"ID":1,"SubDatas":[{"Level":1}]},{"ID":1,"SubDatas":[{"Level":1}]}]`, "HeroLevel"},
		{"shadowed level", "HeroLevel", `[{"ID":1,"SubDatas":[{"Level":1},{"Level":1}]}]`, "HeroLevel"},
		{"missing initial", "HeroLevel", `[{"ID":1,"SubDatas":[{"Level":2}]}]`, "heroID=1"},
		{"gap", "HeroLevel", `[{"ID":1,"SubDatas":[{"Level":1},{"Level":3}]}]`, "HeroLevel"},
		{"nonpositive", "HeroLevel", `[{"ID":1,"SubDatas":[{"Level":1},{"Level":0}]}]`, "HeroLevel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := copyGameDataWithHeroConstant(t, `{"ID":1,"Hero":[1]}`)
			require.NoError(t, os.WriteFile(filepath.Join(dir, tc.table+".json"), []byte(tc.body), 0600))
			out, err := runHeroConstantLoadSubprocess(t, dir)
			require.Error(t, err, out)
			require.Contains(t, out, tc.want)
			require.NotContains(t, out, "LOADED_HERO_IDS")
		})
	}
}
