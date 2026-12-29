package gamedata

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResourceLoadRejectsInvalidPackStructure(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		mutate       func(t *testing.T, root *os.Root)
		wantContains []string
	}{
		{
			name: "ResourcePack three groups two weights",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					findRowByID(t, rows, 1)["GroupWeight"] = []any{10, 10}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "pack group lengths do not match weights"},
		},
		{
			name: "referenced ResourceRadio three groups two weights",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					findRowByID(t, rows, 1)["GroupWeights"] = []any{50, 20}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "radio 1", "group length does not match weights"},
		},
		{
			name: "ResourcePack group radios shorter than group items",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					findRowByID(t, rows, 1)["GroupRadios"] = []any{map[string]any{}, map[string]any{}}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "pack group lengths do not match weights"},
		},
		{
			name: "ResourcePack group items shorter than weights",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					findRowByID(t, rows, 1)["GroupItems"] = []any{
						map[string]any{"1": 10000, "5": 1},
						map[string]any{"2": 10000},
					}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "pack group lengths do not match weights"},
		},
		{
			name: "low-probability group exclusive bad radio reference",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
					return append(rows, map[string]any{
						"ID": 99,
						"GroupItems": []any{
							map[string]any{"2": 100},
							map[string]any{"4": 10},
							map[string]any{"5": 1},
						},
						"GroupWeights": []any{50, 20},
					})
				})
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["Radios"] = map[string]any{"2": 1}
					pack["GroupWeight"] = []any{999998, 1, 1}
					pack["GroupRadios"] = []any{
						map[string]any{},
						map[string]any{},
						map[string]any{"99": 1},
					}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "radio 99", "group length does not match weights"},
		},
		{
			name: "fixed two plus optional group 99 exceeds draw limit",
			mutate: func(t *testing.T, root *os.Root) {
				t.Helper()
				mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
					pack := findRowByID(t, rows, 1)
					pack["GroupRadios"] = []any{
						map[string]any{"1": 98},
						map[string]any{},
						map[string]any{"1": 99},
					}
					return rows
				})
			},
			wantContains: []string{"ResourcePack ID=1:", "radio draws exceed limit 100"},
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

			// Verify fixing broken tables and restarting succeeds cleanly.
			require.NoError(t, root.WriteFile("ResourcePack.json", origPack, 0o600))
			require.NoError(t, root.WriteFile("ResourceRadio.json", origRadio, 0o600))
			out, err = runResourceLoadSubprocess(t, dir, false)
			require.NoError(t, err, out)
			require.Contains(t, out, fmt.Sprintf("LOADED_RESOURCES items=5 item1Max=%d item3Max=100 packs=1 pack1Max=100 radios=2", DefaultMaxAmount))
		})
	}
}

func TestResourceLoadPackBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("mutually exclusive groups each take 98 draws with 2 fixed draws", func(t *testing.T) {
		t.Parallel()
		dir := copyGameDataCatalog(t)
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer func() { require.NoError(t, root.Close()) }()

		mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
			pack := findRowByID(t, rows, 1)
			pack["GroupRadios"] = []any{
				map[string]any{"1": 98},
				map[string]any{},
				map[string]any{"1": 98},
			}
			return rows
		})

		out, err := runResourceLoadSubprocess(t, dir, false)
		require.NoError(t, err, out)
		require.Contains(t, out, fmt.Sprintf("LOADED_RESOURCES items=5 item1Max=%d item3Max=100 packs=1 pack1Max=100 radios=2", DefaultMaxAmount))
	})

	t.Run("unreferenced mismatched radio does not block Load", func(t *testing.T) {
		t.Parallel()
		dir := copyGameDataCatalog(t)
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer func() { require.NoError(t, root.Close()) }()

		mutateJSONRows(t, root, "ResourceRadio.json", func(rows []map[string]any) []map[string]any {
			return append(rows, map[string]any{
				"ID": 99,
				"GroupItems": []any{
					map[string]any{"2": 100},
					map[string]any{"4": 10},
					map[string]any{"5": 1},
				},
				"GroupWeights": []any{50, 20},
			})
		})

		out, err := runResourceLoadSubprocess(t, dir, false)
		require.NoError(t, err, out)
		require.Contains(t, out, fmt.Sprintf("LOADED_RESOURCES items=5 item1Max=%d item3Max=100 packs=1 pack1Max=100 radios=3 radio99ID=99", DefaultMaxAmount))
	})

	t.Run("invalid pack clears globals on Load failure", func(t *testing.T) {
		t.Parallel()
		dir := copyGameDataCatalog(t)
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer func() { require.NoError(t, root.Close()) }()

		mutateJSONRows(t, root, "ResourcePack.json", func(rows []map[string]any) []map[string]any {
			findRowByID(t, rows, 1)["GroupWeight"] = []any{10, 10}
			return rows
		})

		out, err := runResourceLoadSubprocess(t, dir, true)
		require.NoError(t, err, out)
		require.Contains(t, out, "RECOVERED_CLEAN=")
		require.Contains(t, out, "ResourcePack ID=1:")
	})
}

func mutateJSONRows(t *testing.T, root *os.Root, file string, mutate func(rows []map[string]any) []map[string]any) {
	t.Helper()
	raw, err := root.ReadFile(file)
	require.NoError(t, err)
	rows := make([]map[string]any, 0, 1)
	require.NoError(t, json.Unmarshal(raw, &rows))
	out, err := json.Marshal(mutate(rows))
	require.NoError(t, err)
	require.NoError(t, root.WriteFile(file, out, 0o600))
}
