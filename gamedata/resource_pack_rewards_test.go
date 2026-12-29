package gamedata

import (
	"fmt"
	"math"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResourceLoadRejectsInvalidPackRewards(t *testing.T) {
	t.Parallel()

	defaultLoaded := fmt.Sprintf("LOADED_RESOURCES items=5 item1Max=%d item3Max=100 packs=1 pack1Max=100 radios=2", DefaultMaxAmount)

	cases := []struct {
		name         string
		mutate       func(t *testing.T, root *os.Root)
		wantContains []string
	}{
		{
			name: "r41 gap empty pack",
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
			name: "r41 gap fixed item 3 exceeds max 100",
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
			name: "no-group fixed pack exceeds item 3 max",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{"3": 101}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "pack prize for item 3 exceeds max 100"},
		},
		{
			name: "fixed plus group fixed exceeds max on all reachable groups",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{"3": 60}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{map[string]any{"3": 41}, map[string]any{"3": 50}}
					pack["GroupRadios"] = []any{map[string]any{}, map[string]any{}}
					pack["GroupWeight"] = []any{1, 1}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "pack prize for item 3 exceeds max 100"},
		},
		{
			name: "only non-empty pack group has zero weight",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{map[string]any{"3": 1}, map[string]any{}}
					pack["GroupRadios"] = []any{map[string]any{}, map[string]any{}}
					pack["GroupWeight"] = []any{0, 1}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "prize is empty"},
		},
		{
			name: "only within-max pack group has zero weight",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{"3": 50}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{map[string]any{"3": 50}, map[string]any{"3": 51}}
					pack["GroupRadios"] = []any{map[string]any{}, map[string]any{}}
					pack["GroupWeight"] = []any{0, 1}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "pack prize for item 3 exceeds max 100"},
		},
		{
			name: "all reachable nested radio groups are empty",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					return append(rows, map[string]any{
						"ID":           99,
						"GroupItems":   []any{map[string]any{}, map[string]any{"3": 1}},
						"GroupWeights": []any{1, 0},
					})
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"99": 2}
					pack["GroupItems"] = []any{map[string]any{}}
					pack["GroupRadios"] = []any{map[string]any{"99": 3}}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "prize is empty"},
		},
		{
			name: "fixed plus group plus guaranteed radio min times count exceeds max",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					return append(rows, map[string]any{
						"ID": 99,
						"GroupItems": []any{
							map[string]any{"3": 10},
							map[string]any{"3": 15, "2": 5},
							map[string]any{},
						},
						"GroupWeights": []any{1, 1, 0},
					})
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{"3": 40}
					pack["Radios"] = map[string]any{"99": 2}
					pack["GroupItems"] = []any{map[string]any{"3": 11}}
					pack["GroupRadios"] = []any{map[string]any{"99": 3}}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "pack prize for item 3 exceeds max 100"},
		},
		{
			name: "overflow-safe radio multiplication wraparound",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					return append(rows, map[string]any{
						"ID":           99,
						"GroupItems":   []any{map[string]any{"1": uint64(1) << 63}},
						"GroupWeights": []any{1},
					})
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"99": 2}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", fmt.Sprintf("pack prize for item 1 exceeds max %d", DefaultMaxAmount)},
		},
		{
			name: "overflow-safe addition wraparound across fixed group and radio",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					return append(rows, map[string]any{
						"ID":           99,
						"GroupItems":   []any{map[string]any{"1": 1}},
						"GroupWeights": []any{1},
					})
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{"1": uint64(math.MaxInt64)}
					pack["Radios"] = map[string]any{"99": 2}
					pack["GroupItems"] = []any{map[string]any{"1": uint64(math.MaxInt64)}}
					pack["GroupRadios"] = []any{map[string]any{}}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", fmt.Sprintf("pack prize for item 1 exceeds max %d", DefaultMaxAmount)},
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
			for _, want := range tc.wantContains {
				require.Contains(t, out, want)
			}
			require.NotContains(t, out, "LOADED_RESOURCES")

			require.NoError(t, root.WriteFile("ResourcePack.json", origPack, 0o600))
			require.NoError(t, root.WriteFile("ResourceRadio.json", origRadio, 0o600))
			out, err = runResourceLoadSubprocess(t, dir, false)
			require.NoError(t, err, out)
			require.Contains(t, out, defaultLoaded)
		})
	}
}

func TestResourceLoadAcceptsValidPackRewardBoundaries(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mutate func(t *testing.T, root *os.Root)
	}{
		{
			name:   "original catalog unmodified",
			mutate: func(*testing.T, *os.Root) {},
		},
		{
			name: "no-group fixed pack at exact item 3 max",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{"3": 100}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
		{
			name: "exact item 3 max across fixed group and guaranteed radio min times count",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					return append(rows, map[string]any{
						"ID": 99,
						"GroupItems": []any{
							map[string]any{"3": 10},
							map[string]any{"3": 25},
							map[string]any{},
						},
						"GroupWeights": []any{1, 1, 0},
					})
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{"3": 40}
					pack["Radios"] = map[string]any{"99": 2}
					pack["GroupItems"] = []any{map[string]any{"3": 10}}
					pack["GroupRadios"] = []any{map[string]any{"99": 3}}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
		{
			name: "positive-weight radio with empty and non-empty branches can still yield prize",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					return append(rows, map[string]any{
						"ID":           99,
						"GroupItems":   []any{map[string]any{}, map[string]any{"3": 1}},
						"GroupWeights": []any{1, 1},
					})
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"99": 1}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
		{
			name: "random radio high option exceeds max while lower option fits",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					return append(rows, map[string]any{
						"ID":           99,
						"GroupItems":   []any{map[string]any{"3": 1}, map[string]any{"3": 101}},
						"GroupWeights": []any{1, 1},
					})
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{"99": 1}
					pack["GroupItems"] = []any{}
					pack["GroupRadios"] = []any{}
					pack["GroupWeight"] = []any{1}
					return rows
				})
			},
		},
		{
			name: "zero-weight invalid pack groups ignored when positive-weight group is valid",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{map[string]any{}, map[string]any{"3": 101}, map[string]any{"3": 100}}
					pack["GroupRadios"] = []any{map[string]any{}, map[string]any{}, map[string]any{}}
					pack["GroupWeight"] = []any{0, 0, 1}
					return rows
				})
			},
		},
		{
			name: "one valid reachable pack group allows pack despite invalid sibling pack groups",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{}
					pack["Radios"] = map[string]any{}
					pack["GroupItems"] = []any{map[string]any{}, map[string]any{"3": 101}, map[string]any{"3": 50}}
					pack["GroupRadios"] = []any{map[string]any{}, map[string]any{}, map[string]any{}}
					pack["GroupWeight"] = []any{1, 1, 1}
					return rows
				})
			},
		},
		{
			name: "zero-weight over-max radio branch does not reject",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					return append(rows, map[string]any{
						"ID":           99,
						"GroupItems":   []any{map[string]any{"3": 10}, map[string]any{"3": 101}},
						"GroupWeights": []any{1, 0},
					})
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Items"] = map[string]any{"3": 90}
					pack["Radios"] = map[string]any{"99": 1}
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

func TestResourceLoadPackRewardFailureClearsGlobals(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, root *os.Root)
		want   string
	}{
		{
			name: "empty pack clears globals",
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
			want: "prize is empty",
		},
		{
			name: "over-max pack clears globals",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					findRowByID(t, rows, 1)["Items"] = map[string]any{"3": 101}
					return rows
				})
			},
			want: "pack prize for item 3 exceeds max 100",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := copyGameDataCatalog(t)
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()

			tc.mutate(t, root)

			out, err := runResourceLoadSubprocess(t, dir, true)
			require.NoError(t, err, out)
			require.Contains(t, out, "RECOVERED_CLEAN=")
			require.Contains(t, out, "ResourcePack ID=1:")
			require.Contains(t, out, tc.want)
		})
	}
}
