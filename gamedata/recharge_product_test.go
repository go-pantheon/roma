package gamedata

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"testing"

	recharge_base "github.com/go-pantheon/roma/gen/gamedata/base/recharge"
	"github.com/stretchr/testify/require"
)

const (
	rechargeLoadDirEnv     = "ROMA_TEST_RECHARGE_LOAD_DIR"
	rechargeLoadGoodDirEnv = "ROMA_TEST_RECHARGE_GOOD_DIR"
	rechargeLoadBadDirEnv  = "ROMA_TEST_RECHARGE_BAD_DIR"
)

func TestRechargeProductLoadSubprocess(t *testing.T) {
	t.Parallel()

	if goodDir, badDir := os.Getenv(rechargeLoadGoodDirEnv), os.Getenv(rechargeLoadBadDirEnv); goodDir != "" && badDir != "" {
		Load(goodDir)
		assertAllLoadedGlobalsPresent(t)
		assertOriginalRechargeProducts(t)

		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			Load(badDir)
		}()
		require.NotNil(t, recovered, "expected Load on duplicate RechargeProduct to panic")
		require.Contains(t, fmt.Sprint(recovered), "RechargeProduct duplicate ID=1")

		assertAllLoadedGlobalsCleared(t)
		require.Nil(t, GetRechargeProductData(2))
		require.Nil(t, GetRechargeProductData(3))

		Load(goodDir)
		assertAllLoadedGlobalsPresent(t)
		assertOriginalRechargeProducts(t)

		fmt.Printf("RECHARGE_RECOVERY_OK panic=%v\n", recovered)
		return
	}

	dir := os.Getenv(rechargeLoadDirEnv)
	if dir == "" {
		return
	}

	Load(dir)
	p1 := GetRechargeProductData(1)
	p2 := GetRechargeProductData(2)
	p3 := GetRechargeProductData(3)
	require.NotNil(t, p1)
	require.NotNil(t, p2)
	require.NotNil(t, p3)
	extra := ""
	if p4 := GetRechargeProductData(4); p4 != nil {
		extra = fmt.Sprintf(" p4SKU=%d p4Price=%d p4Prize1=%d", p4.ProductID, p4.Price, p4.Prize[1])
	}
	fmt.Printf(
		"LOADED_RECHARGE count=%d p1SKU=%d p1Price=%d p1Prize1=%d p2SKU=%d p2Price=%d p2Prize1=%d p3SKU=%d p3Price=%d p3Prize1=%d%s\n",
		len(GetRechargeProductDataList()),
		p1.ProductID, p1.Price, p1.Prize[1],
		p2.ProductID, p2.Price, p2.Prize[1],
		p3.ProductID, p3.Price, p3.Prize[1],
		extra,
	)
}

func assertOriginalRechargeProducts(t *testing.T) {
	t.Helper()

	require.Len(t, GetRechargeProductDataList(), 3)

	p1 := GetRechargeProductData(1)
	require.NotNil(t, p1)
	require.Equal(t, uint64(1), p1.ProductID)
	require.Equal(t, uint64(99), p1.Price)
	require.Equal(t, map[int64]uint64{1: 1000}, p1.Prize)

	p2 := GetRechargeProductData(2)
	require.NotNil(t, p2)
	require.Equal(t, uint64(2), p2.ProductID)
	require.Equal(t, uint64(999), p2.Price)
	require.Equal(t, map[int64]uint64{1: 12000}, p2.Prize)

	p3 := GetRechargeProductData(3)
	require.NotNil(t, p3)
	require.Equal(t, uint64(3), p3.ProductID)
	require.Equal(t, uint64(1999), p3.Price)
	require.Equal(t, map[int64]uint64{1: 28000}, p3.Prize)
}

func TestRechargeProductLoadRejectsDuplicateIDs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mutate func(t *testing.T, rows []map[string]any) []map[string]any
		want   string
	}{
		{
			name: "identical duplicate ID",
			mutate: func(t *testing.T, rows []map[string]any) []map[string]any {
				t.Helper()
				dup := cloneJSONRow(t, findRowByID(t, rows, 1))
				return append(rows, dup)
			},
			want: "RechargeProduct duplicate ID=1",
		},
		{
			name: "different price forward order",
			mutate: func(t *testing.T, rows []map[string]any) []map[string]any {
				t.Helper()
				dup := cloneJSONRow(t, findRowByID(t, rows, 1))
				dup["Price"] = 199
				return append(rows, dup)
			},
			want: "RechargeProduct duplicate ID=1",
		},
		{
			name: "different price reverse order",
			mutate: func(t *testing.T, rows []map[string]any) []map[string]any {
				t.Helper()
				dup := cloneJSONRow(t, findRowByID(t, rows, 1))
				dup["Price"] = 199
				return append([]map[string]any{dup}, rows...)
			},
			want: "RechargeProduct duplicate ID=1",
		},
		{
			name: "different SKU same ID",
			mutate: func(t *testing.T, rows []map[string]any) []map[string]any {
				t.Helper()
				dup := cloneJSONRow(t, findRowByID(t, rows, 2))
				dup["ProductID"] = 999
				return append(rows, dup)
			},
			want: "RechargeProduct duplicate ID=2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := copyGameDataCatalog(t)
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()

			original, err := root.ReadFile("RechargeProduct.json")
			require.NoError(t, err)

			rows := make([]map[string]any, 0, 3)
			require.NoError(t, json.Unmarshal(original, &rows))
			mutated, err := json.Marshal(tc.mutate(t, rows))
			require.NoError(t, err)
			require.NoError(t, root.WriteFile("RechargeProduct.json", mutated, 0o600))

			out, err := runRechargeLoadSubprocess(t, dir)
			require.Error(t, err, out)
			require.Contains(t, out, tc.want)
			require.NotContains(t, out, "LOADED_RECHARGE")

			require.NoError(t, root.WriteFile("RechargeProduct.json", original, 0o600))
			out, err = runRechargeLoadSubprocess(t, dir)
			require.NoError(t, err, out)
			require.Contains(
				t,
				out,
				"LOADED_RECHARGE count=3 p1SKU=1 p1Price=99 p1Prize1=1000 p2SKU=2 p2Price=999 p2Prize1=12000 p3SKU=3 p3Price=1999 p3Prize1=28000",
			)
		})
	}
}

func TestRechargeProductAllowsSameSKUWithDifferentID(t *testing.T) {
	t.Parallel()

	dir := copyGameDataCatalog(t)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()

	mutateJSONRows(t, root, "RechargeProduct.json", func(rows []map[string]any) []map[string]any {
		return append(rows, map[string]any{
			"ID":        4,
			"Name":      "Shared SKU Gift",
			"ProductID": 1,
			"Price":     299,
			"Prize":     map[string]any{"1": 3000},
		})
	})

	out, err := runRechargeLoadSubprocess(t, dir)
	require.NoError(t, err, out)
	require.Contains(
		t,
		out,
		"LOADED_RECHARGE count=4 p1SKU=1 p1Price=99 p1Prize1=1000 p2SKU=2 p2Price=999 p2Prize1=12000 p3SKU=3 p3Price=1999 p3Prize1=28000 p4SKU=1 p4Price=299 p4Prize1=3000",
	)
}

func TestRechargeProductDuplicateLoadClearsAllGlobalsAndRecovers(t *testing.T) {
	t.Parallel()

	goodDir := copyGameDataCatalog(t)
	badDir := copyGameDataCatalog(t)
	root, err := os.OpenRoot(badDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()

	mutateJSONRows(t, root, "RechargeProduct.json", func(rows []map[string]any) []map[string]any {
		dup := cloneJSONRow(t, findRowByID(t, rows, 1))
		dup["Price"] = 199
		return append([]map[string]any{dup}, rows...)
	})

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRechargeProductLoadSubprocess$") //nolint:gosec // re-exec current test binary
	cmd.Env = append(
		os.Environ(),
		rechargeLoadGoodDirEnv+"="+goodDir,
		rechargeLoadBadDirEnv+"="+badDir,
	)
	out, err := cmd.CombinedOutput()
	output := string(out)
	require.NoError(t, err, output)
	require.Contains(t, output, "RECHARGE_RECOVERY_OK panic=RechargeProduct duplicate ID=1")
}

func TestValidateRechargeProductTable(t *testing.T) {
	t.Parallel()

	makeProduct := func(id int64, sku, price uint64) *RechargeProductData {
		return &RechargeProductData{
			RechargeProductDataGen: &RechargeProductDataGen{
				ProductDataBaseGen: &recharge_base.ProductDataBaseGen{
					ID:        id,
					ProductID: sku,
					Price:     price,
				},
			},
		}
	}

	p1 := makeProduct(1, 1, 99)
	p2 := makeProduct(2, 1, 199)
	dupP1 := makeProduct(1, 9, 199)

	require.NoError(t, validateResourceTable("RechargeProduct", []*RechargeProductData{p1, p2}, map[int64]*RechargeProductData{1: p1, 2: p2}, rechargeProductID))

	err := validateResourceTable("RechargeProduct", []*RechargeProductData{p1, nil}, map[int64]*RechargeProductData{1: p1}, rechargeProductID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "RechargeProduct contains nil entry")

	err = validateResourceTable("RechargeProduct", []*RechargeProductData{p1, dupP1}, map[int64]*RechargeProductData{1: dupP1}, rechargeProductID)
	require.Error(t, err)
	require.EqualError(t, err, "RechargeProduct duplicate ID=1")

	err = validateResourceTable("RechargeProduct", []*RechargeProductData{p1, p2}, map[int64]*RechargeProductData{1: dupP1, 2: p2}, rechargeProductID)
	require.Error(t, err)
	require.EqualError(t, err, "RechargeProduct index mismatch ID=1")
}

func runRechargeLoadSubprocess(t *testing.T, dir string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRechargeProductLoadSubprocess$") //nolint:gosec // re-exec current test binary
	cmd.Env = append(os.Environ(), rechargeLoadDirEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestRechargeProductRejectsInvalidPrizesOnLoad(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		prize       map[string]any
		wantContain string
	}{
		{
			name:        "empty_prize",
			prize:       map[string]any{},
			wantContain: "RechargeProduct ID=1: empty prize",
		},
		{
			name:        "non_positive_item_id",
			prize:       map[string]any{"0": 10},
			wantContain: "RechargeProduct ID=1: non-positive item ID=0",
		},
		{
			name:        "unknown_item_id",
			prize:       map[string]any{"99999": 10},
			wantContain: "RechargeProduct ID=1: unknown item ID=99999",
		},
		{
			name:        "zero_amount",
			prize:       map[string]any{"1": 0},
			wantContain: "RechargeProduct ID=1: zero amount for item ID=1",
		},
		{
			name:        "exceeds_item_max",
			prize:       map[string]any{"3": 101},
			wantContain: "RechargeProduct ID=1: item ID=3 amount=101 exceeds max=100",
		},
		{
			name:        "exceeds_max_int64",
			prize:       map[string]any{"1": uint64(DefaultMaxAmount) + 1},
			wantContain: "RechargeProduct ID=1: item ID=1 amount=9223372036854775808 exceeds max=9223372036854775807",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := copyGameDataCatalog(t)
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()

			mutateJSONRows(t, root, "RechargeProduct.json", func(rows []map[string]any) []map[string]any {
				findRowByID(t, rows, 1)["Prize"] = tc.prize
				return rows
			})

			out, err := runRechargeLoadSubprocess(t, dir)
			require.Error(t, err, out)
			require.Contains(t, out, tc.wantContain)
		})
	}

	t.Run("exact_item_max_allowed", func(t *testing.T) {
		t.Parallel()
		dir := copyGameDataCatalog(t)
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer func() { require.NoError(t, root.Close()) }()

		mutateJSONRows(t, root, "RechargeProduct.json", func(rows []map[string]any) []map[string]any {
			findRowByID(t, rows, 1)["Prize"] = map[string]any{"1": 1000, "3": 100}
			return rows
		})

		out, err := runRechargeLoadSubprocess(t, dir)
		require.NoError(t, err, out)
		require.Contains(t, out, "LOADED_RECHARGE count=3")
	})
}

//nolint:paralleltest // mutates package-level gamedata globals
func TestRechargeProductInvalidPrizeClearsGlobalsAndRecovers(t *testing.T) {
	goodDir := copyGameDataCatalog(t)
	badDir := copyGameDataCatalog(t)
	root, err := os.OpenRoot(badDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()

	mutateJSONRows(t, root, "RechargeProduct.json", func(rows []map[string]any) []map[string]any {
		findRowByID(t, rows, 1)["Prize"] = map[string]any{"3": 101}
		return rows
	})

	Load(goodDir)
	assertAllLoadedGlobalsPresent(t)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		Load(badDir)
	}()
	require.NotNil(t, recovered)
	require.Contains(t, fmt.Sprint(recovered), "RechargeProduct ID=1: item ID=3 amount=101 exceeds max=100")
	assertAllLoadedGlobalsCleared(t)

	Load(goodDir)
	assertAllLoadedGlobalsPresent(t)
}

func mutateRechargeProductRowsExact(t *testing.T, root *os.Root, mutate func(rows []map[string]any) []map[string]any) {
	t.Helper()

	raw, err := root.ReadFile("RechargeProduct.json")
	require.NoError(t, err)

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var rows []map[string]any
	require.NoError(t, dec.Decode(&rows))

	mutated, err := json.Marshal(mutate(rows))
	require.NoError(t, err)
	require.NoError(t, root.WriteFile("RechargeProduct.json", mutated, 0o600))
}

func findRechargeRowByIDExact(t *testing.T, rows []map[string]any, targetID int64) map[string]any {
	t.Helper()

	for _, row := range rows {
		num, ok := row["ID"].(json.Number)
		if !ok {
			continue
		}
		id, err := num.Int64()
		if err == nil && id == targetID {
			return row
		}
	}
	t.Fatalf("RechargeProduct row ID=%d not found", targetID)
	return nil
}

func TestRechargeProductRejectsInvalidPriceAndProductIDOnLoad(t *testing.T) {
	t.Parallel()

	const (
		maxInt64Uint  = uint64(math.MaxInt64)
		overInt64Uint = uint64(math.MaxInt64) + 1
		maxInt64Str   = "9223372036854775807"
		overInt64Str  = "9223372036854775808"
	)

	cases := []struct {
		name        string
		rowID       int64
		mutate      func(row map[string]any)
		wantContain string
	}{
		{
			name:        "first_row_product_id_zero",
			rowID:       1,
			mutate:      func(row map[string]any) { row["ProductID"] = uint64(0) },
			wantContain: "RechargeProduct ID=1: ProductID=0 out of range 1.." + maxInt64Str,
		},
		{
			name:        "non_first_row_product_id_omitted",
			rowID:       2,
			mutate:      func(row map[string]any) { delete(row, "ProductID") },
			wantContain: "RechargeProduct ID=2: ProductID=0 out of range 1.." + maxInt64Str,
		},
		{
			name:        "first_row_product_id_exceeds_max_int64",
			rowID:       1,
			mutate:      func(row map[string]any) { row["ProductID"] = overInt64Uint },
			wantContain: "RechargeProduct ID=1: ProductID=" + overInt64Str + " out of range 1.." + maxInt64Str,
		},
		{
			name:        "non_first_row_product_id_exceeds_max_int64",
			rowID:       3,
			mutate:      func(row map[string]any) { row["ProductID"] = overInt64Uint },
			wantContain: "RechargeProduct ID=3: ProductID=" + overInt64Str + " out of range 1.." + maxInt64Str,
		},
		{
			name:        "first_row_price_zero",
			rowID:       1,
			mutate:      func(row map[string]any) { row["Price"] = uint64(0) },
			wantContain: "RechargeProduct ID=1: Price=0 out of range 1.." + maxInt64Str,
		},
		{
			name:        "non_first_row_price_omitted",
			rowID:       3,
			mutate:      func(row map[string]any) { delete(row, "Price") },
			wantContain: "RechargeProduct ID=3: Price=0 out of range 1.." + maxInt64Str,
		},
		{
			name:        "first_row_price_exceeds_max_int64",
			rowID:       1,
			mutate:      func(row map[string]any) { row["Price"] = overInt64Uint },
			wantContain: "RechargeProduct ID=1: Price=" + overInt64Str + " out of range 1.." + maxInt64Str,
		},
		{
			name:        "non_first_row_price_exceeds_max_int64",
			rowID:       2,
			mutate:      func(row map[string]any) { row["Price"] = overInt64Uint },
			wantContain: "RechargeProduct ID=2: Price=" + overInt64Str + " out of range 1.." + maxInt64Str,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := copyGameDataCatalog(t)
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()

			mutateRechargeProductRowsExact(t, root, func(rows []map[string]any) []map[string]any {
				tc.mutate(findRechargeRowByIDExact(t, rows, tc.rowID))
				return rows
			})

			out, err := runRechargeLoadSubprocess(t, dir)
			require.Error(t, err, out)
			require.Contains(t, out, tc.wantContain)
			require.NotContains(t, out, "LOADED_RECHARGE")
		})
	}

	t.Run("duplicate_id_checked_before_price_and_product_id", func(t *testing.T) {
		t.Parallel()
		dir := copyGameDataCatalog(t)
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer func() { require.NoError(t, root.Close()) }()

		mutateRechargeProductRowsExact(t, root, func(rows []map[string]any) []map[string]any {
			findRechargeRowByIDExact(t, rows, 1)["Price"] = uint64(0)
			dup := map[string]any{
				"ID":        int64(1),
				"Name":      "Dup Zero Price",
				"ProductID": uint64(0),
				"Price":     uint64(0),
				"Prize":     map[string]any{"1": uint64(10)},
			}
			return append(rows, dup)
		})

		out, err := runRechargeLoadSubprocess(t, dir)
		require.Error(t, err, out)
		require.Contains(t, out, "RechargeProduct duplicate ID=1")
	})

	t.Run("exact_positive_bounds_and_shared_sku_allowed", func(t *testing.T) {
		t.Parallel()
		dir := copyGameDataCatalog(t)
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer func() { require.NoError(t, root.Close()) }()

		mutateRechargeProductRowsExact(t, root, func(rows []map[string]any) []map[string]any {
			r1 := findRechargeRowByIDExact(t, rows, 1)
			r1["ProductID"] = uint64(1)
			r1["Price"] = uint64(1)

			r2 := findRechargeRowByIDExact(t, rows, 2)
			r2["ProductID"] = maxInt64Uint
			r2["Price"] = maxInt64Uint

			return append(rows, map[string]any{
				"ID":        int64(4),
				"Name":      "Shared Max SKU",
				"ProductID": maxInt64Uint,
				"Price":     uint64(1),
				"Prize":     map[string]any{"1": uint64(500)},
			})
		})

		out, err := runRechargeLoadSubprocess(t, dir)
		require.NoError(t, err, out)
		require.Contains(
			t,
			out,
			"LOADED_RECHARGE count=4 p1SKU=1 p1Price=1 p1Prize1=1000 "+
				"p2SKU="+strconv.FormatUint(maxInt64Uint, 10)+" p2Price="+strconv.FormatUint(maxInt64Uint, 10)+" p2Prize1=12000 "+
				"p3SKU=3 p3Price=1999 p3Prize1=28000 "+
				"p4SKU="+strconv.FormatUint(maxInt64Uint, 10)+" p4Price=1 p4Prize1=500",
		)
	})
}

//nolint:paralleltest // mutates package-level gamedata globals
func TestRechargeProductInvalidPriceOrProductIDClearsGlobalsAndRecovers(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(row map[string]any)
		wantContain string
	}{
		{
			name:        "zero_price_non_first_row",
			mutate:      func(row map[string]any) { row["Price"] = uint64(0) },
			wantContain: "RechargeProduct ID=2: Price=0 out of range 1..9223372036854775807",
		},
		{
			name:        "over_max_product_id_non_first_row",
			mutate:      func(row map[string]any) { row["ProductID"] = uint64(math.MaxInt64) + 1 },
			wantContain: "RechargeProduct ID=2: ProductID=9223372036854775808 out of range 1..9223372036854775807",
		},
	}

	goodDir := copyGameDataCatalog(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			badDir := copyGameDataCatalog(t)
			root, err := os.OpenRoot(badDir)
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()

			mutateRechargeProductRowsExact(t, root, func(rows []map[string]any) []map[string]any {
				tc.mutate(findRechargeRowByIDExact(t, rows, 2))
				return rows
			})

			Load(goodDir)
			assertAllLoadedGlobalsPresent(t)
			assertOriginalRechargeProducts(t)

			var recovered any
			func() {
				defer func() { recovered = recover() }()
				Load(badDir)
			}()
			require.NotNil(t, recovered)
			require.Contains(t, fmt.Sprint(recovered), tc.wantContain)
			assertAllLoadedGlobalsCleared(t)

			Load(goodDir)
			assertAllLoadedGlobalsPresent(t)
			assertOriginalRechargeProducts(t)
		})
	}
}
