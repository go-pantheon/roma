package gamedata

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	resource_base "github.com/go-pantheon/roma/gen/gamedata/base/resource"
	"github.com/stretchr/testify/require"
)

const (
	resourceLoadDirEnv          = "ROMA_TEST_RESOURCE_LOAD_DIR"
	resourceLoadRecoverCheckEnv = "ROMA_TEST_RESOURCE_LOAD_RECOVER"
)

func TestResourceDuplicateLoadSubprocess(t *testing.T) {
	t.Parallel()
	dir := os.Getenv(resourceLoadDirEnv)
	if dir == "" {
		return
	}

	if os.Getenv(resourceLoadRecoverCheckEnv) == "1" {
		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			Load(dir)
		}()
		if recovered == nil {
			t.Fatal("expected Load to panic")
		}
		if len(GetResourceItemDataList()) != 0 || GetResourceItemData(3) != nil {
			t.Fatalf("expected ResourceItem globals cleared after failed Load, got len=%d", len(GetResourceItemDataList()))
		}
		if len(GetResourcePackDataList()) != 0 || GetResourcePackData(1) != nil {
			t.Fatalf("expected ResourcePack globals cleared after failed Load, got len=%d", len(GetResourcePackDataList()))
		}
		if len(GetResourceRadioDataList()) != 0 || GetResourceRadioData(1) != nil {
			t.Fatalf("expected ResourceRadio globals cleared after failed Load, got len=%d", len(GetResourceRadioDataList()))
		}
		fmt.Printf("RECOVERED_CLEAN=%v\n", recovered)
		return
	}

	Load(dir)
	item1 := GetResourceItemData(1)
	item3 := GetResourceItemData(3)
	pack1 := GetResourcePackData(1)
	extra := ""
	if item99 := GetResourceItemData(99); item99 != nil {
		extra += fmt.Sprintf(" item99Max=%d", item99.Max())
	}
	if pack99 := GetResourcePackData(99); pack99 != nil {
		extra += fmt.Sprintf(" pack99Max=%d", pack99.Max())
	}
	if radio99 := GetResourceRadioData(99); radio99 != nil {
		extra += fmt.Sprintf(" radio99ID=%d", radio99.ID)
	}
	fmt.Printf(
		"LOADED_RESOURCES items=%d item1Max=%d item3Max=%d packs=%d pack1Max=%d radios=%d%s\n",
		len(GetResourceItemDataList()),
		item1.Max(),
		item3.Max(),
		len(GetResourcePackDataList()),
		pack1.Max(),
		len(GetResourceRadioDataList()),
		extra,
	)
}

func TestResourceLoadRejectsDuplicateIDs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		tableFile    string
		mutate       func(t *testing.T, rows []map[string]any) []map[string]any
		wantContains []string
	}{
		{
			name:      "ResourceItem duplicate ID 3 at front",
			tableFile: "ResourceItem.json",
			mutate: func(t *testing.T, rows []map[string]any) []map[string]any {
				t.Helper()
				dup := cloneJSONRow(t, findRowByID(t, rows, 3))
				dup["Name"] = "Steak Copy"
				dup["Max"] = 11
				return append([]map[string]any{dup}, rows...)
			},
			wantContains: []string{"ResourceItem", "ID=3"},
		},
		{
			name:      "ResourceItem duplicate ID 3 at end",
			tableFile: "ResourceItem.json",
			mutate: func(t *testing.T, rows []map[string]any) []map[string]any {
				t.Helper()
				dup := cloneJSONRow(t, findRowByID(t, rows, 3))
				dup["Name"] = "Steak Copy"
				dup["Max"] = 11
				return append(rows, dup)
			},
			wantContains: []string{"ResourceItem", "ID=3"},
		},
		{
			name:      "ResourcePack duplicate ID 1 at front",
			tableFile: "ResourcePack.json",
			mutate: func(t *testing.T, rows []map[string]any) []map[string]any {
				t.Helper()
				dup := cloneJSONRow(t, findRowByID(t, rows, 1))
				dup["Name"] = "Pack Copy"
				dup["Max"] = 11
				return append([]map[string]any{dup}, rows...)
			},
			wantContains: []string{"ResourcePack", "ID=1"},
		},
		{
			name:      "ResourcePack duplicate ID 1 at end",
			tableFile: "ResourcePack.json",
			mutate: func(t *testing.T, rows []map[string]any) []map[string]any {
				t.Helper()
				dup := cloneJSONRow(t, findRowByID(t, rows, 1))
				dup["Name"] = "Pack Copy"
				dup["Max"] = 11
				return append(rows, dup)
			},
			wantContains: []string{"ResourcePack", "ID=1"},
		},
		{
			name:      "ResourceRadio duplicate ID 1 at front",
			tableFile: "ResourceRadio.json",
			mutate: func(t *testing.T, rows []map[string]any) []map[string]any {
				t.Helper()
				dup := cloneJSONRow(t, findRowByID(t, rows, 1))
				return append([]map[string]any{dup}, rows...)
			},
			wantContains: []string{"ResourceRadio", "ID=1"},
		},
		{
			name:      "ResourceRadio duplicate ID 2 at end",
			tableFile: "ResourceRadio.json",
			mutate: func(t *testing.T, rows []map[string]any) []map[string]any {
				t.Helper()
				dup := cloneJSONRow(t, findRowByID(t, rows, 2))
				return append(rows, dup)
			},
			wantContains: []string{"ResourceRadio", "ID=2"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := copyGameDataCatalog(t)
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()

			original, err := root.ReadFile(tc.tableFile)
			require.NoError(t, err)

			rows := make([]map[string]any, 0, 1)
			require.NoError(t, json.Unmarshal(original, &rows))
			mutated, err := json.Marshal(tc.mutate(t, rows))
			require.NoError(t, err)
			require.NoError(t, root.WriteFile(tc.tableFile, mutated, 0o600))

			out, err := runResourceLoadSubprocess(t, dir, false)
			require.Error(t, err, out)
			for _, want := range tc.wantContains {
				require.Contains(t, out, want)
			}
			require.NotContains(t, out, "LOADED_RESOURCES")

			// Verify fixing the broken table and restarting succeeds cleanly.
			require.NoError(t, root.WriteFile(tc.tableFile, original, 0o600))
			out, err = runResourceLoadSubprocess(t, dir, false)
			require.NoError(t, err, out)
			require.Contains(t, out, fmt.Sprintf("LOADED_RESOURCES items=5 item1Max=%d item3Max=100 packs=1 pack1Max=100 radios=2", DefaultMaxAmount))
		})
	}
}

func TestResourceLoadPreservesValidCatalogAndCrossTableIDs(t *testing.T) {
	t.Parallel()

	dir := copyGameDataCatalog(t)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()

	// Add the same new ID (99) across ResourceItem, ResourcePack, and ResourceRadio
	// to verify cross-table same IDs and valid Max values are preserved.
	appendRow := func(file string, extra map[string]any) {
		raw, err := root.ReadFile(file)
		require.NoError(t, err)
		rows := make([]map[string]any, 0, 1)
		require.NoError(t, json.Unmarshal(raw, &rows))
		rows = append(rows, extra)
		out, err := json.Marshal(rows)
		require.NoError(t, err)
		require.NoError(t, root.WriteFile(file, out, 0o600))
	}

	appendRow("ResourceItem.json", map[string]any{
		"ID":            99,
		"Name":          "Cross Table Item",
		"ItemTypeInt":   2,
		"ValueStr":      0,
		"QualityInt":    1,
		"Stackable":     true,
		"RecoverPerSec": 0,
		"Max":           50,
	})
	appendRow("ResourcePack.json", map[string]any{
		"ID":          99,
		"Name":        "Cross Table Pack",
		"ItemTypeInt": 3,
		"Max":         0,
		"Items":       map[string]any{"1": 1},
		"Radios":      map[string]any{},
		"GroupItems":  []any{},
		"GroupRadios": []any{},
		"GroupWeight": []any{1},
	})
	appendRow("ResourceRadio.json", map[string]any{
		"ID":           99,
		"GroupItems":   []any{map[string]any{"1": 1}},
		"GroupWeights": []any{1},
	})

	out, err := runResourceLoadSubprocess(t, dir, false)
	require.NoError(t, err, out)
	require.Contains(
		t,
		out,
		fmt.Sprintf(
			"LOADED_RESOURCES items=6 item1Max=%d item3Max=100 packs=2 pack1Max=100 radios=3 item99Max=50 pack99Max=%d radio99ID=99",
			DefaultMaxAmount,
			DefaultMaxAmount,
		),
	)
}

func TestResourceLoadClearsStateOnFailure(t *testing.T) {
	t.Parallel()

	dir := copyGameDataCatalog(t)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()

	raw, err := root.ReadFile("ResourceItem.json")
	require.NoError(t, err)
	rows := make([]map[string]any, 0, 1)
	require.NoError(t, json.Unmarshal(raw, &rows))
	rows = append(rows, cloneJSONRow(t, findRowByID(t, rows, 3)))
	mutated, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, root.WriteFile("ResourceItem.json", mutated, 0o600))

	out, err := runResourceLoadSubprocess(t, dir, true)
	require.NoError(t, err, out)
	require.Contains(t, out, "RECOVERED_CLEAN=")
	require.Contains(t, out, "ResourceItem")
	require.Contains(t, out, "ID=3")
}

func TestValidateResourceTable(t *testing.T) {
	t.Parallel()

	itemID := func(row *ResourceItemData) (int64, bool) {
		if row == nil || row.ResourceItemDataGen == nil || row.ItemDataBaseGen == nil {
			return 0, false
		}
		return row.ID, true
	}
	makeItem := func(id int64, maxAmount uint64) *ResourceItemData {
		return &ResourceItemData{
			ResourceItemDataGen: &ResourceItemDataGen{
				ItemDataBaseGen: &resource_base.ItemDataBaseGen{
					ID:  id,
					Max: maxAmount,
				},
			},
		}
	}

	a := makeItem(1, 0)
	b := makeItem(3, 100)
	dupB := makeItem(3, 11)

	require.NoError(t, validateResourceTable("ResourceItem", []*ResourceItemData{a, b}, map[int64]*ResourceItemData{1: a, 3: b}, itemID))
	require.NoError(t, validateResourceTable("ResourceItem", nil, nil, itemID))

	err := validateResourceTable("ResourceItem", []*ResourceItemData{a, nil}, map[int64]*ResourceItemData{1: a}, itemID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "ResourceItem")

	err = validateResourceTable("ResourceItem", []*ResourceItemData{a, b, dupB}, map[int64]*ResourceItemData{1: a, 3: dupB}, itemID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "ResourceItem")
	require.Contains(t, err.Error(), "ID=3")

	err = validateResourceTable("ResourceItem", []*ResourceItemData{b, b}, map[int64]*ResourceItemData{3: b}, itemID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "ResourceItem")
	require.Contains(t, err.Error(), "ID=3")

	err = validateResourceTable("ResourceItem", []*ResourceItemData{a, b}, map[int64]*ResourceItemData{1: a, 3: dupB}, itemID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "ResourceItem")
	require.Contains(t, err.Error(), "ID=3")
}

func copyGameDataCatalog(t *testing.T) string {
	t.Helper()
	srcDir := filepath.Join("..", "gen", "gamedata", "json")
	dstDir := t.TempDir()
	require.NoError(t, os.CopyFS(dstDir, os.DirFS(srcDir)))
	return dstDir
}

func findRowByID(t *testing.T, rows []map[string]any, id float64) map[string]any {
	t.Helper()
	for _, row := range rows {
		if got, ok := row["ID"].(float64); ok && got == id {
			return row
		}
	}
	t.Fatalf("row with ID=%v not found", id)
	return nil
}

func cloneJSONRow(t *testing.T, row map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(row)
	require.NoError(t, err)
	var cloned map[string]any
	require.NoError(t, json.Unmarshal(raw, &cloned))
	return cloned
}

func runResourceLoadSubprocess(t *testing.T, dir string, recoverCheck bool) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestResourceDuplicateLoadSubprocess$") //nolint:gosec // re-exec current test binary
	env := append(os.Environ(), resourceLoadDirEnv+"="+dir)
	if recoverCheck {
		env = append(env, resourceLoadRecoverCheckEnv+"=1")
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}
