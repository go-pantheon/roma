//go:build integration

package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestRunMatchPostgres(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("ROMA_SETTLEMENT_TEST_DSN")
	require.NotEmpty(t, dsn, "ROMA_SETTLEMENT_TEST_DSN is required for integration")
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	require.Equal(t, "roma_settlement_test", cfg.ConnConfig.Database)
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, root.WriteFile("config.yaml", []byte(fmt.Sprintf("data:\n  postgresql:\n    source: %q\n    database: roma_settlement_test\n", dsn)), 0600))
	id := time.Now().UnixNano()
	req := fmt.Sprintf(`{"match_id":%d,"player_a":10,"player_b":42,"winner":10,"points":17}`, id)
	var out bytes.Buffer
	require.NoError(t, run("settle", path, "", strings.NewReader(req), &out))
	var result settlement.Result
	require.NoError(t, json.Unmarshal(out.Bytes(), &result))
	require.Equal(t, id, result.MatchID)
	require.EqualValues(t, 17, result.DeltaA)
	require.EqualValues(t, -17, result.DeltaB)
	out.Reset()
	require.ErrorIs(t, run("settle", path, "", strings.NewReader(strings.Replace(req, "17}", "18}", 1)), &out), settlement.ErrConflict)
	require.Empty(t, out.Bytes())
	require.NoError(t, run("match", path, "", strings.NewReader(fmt.Sprintf(`{"match_id":%d}`, id)), &out))
	var again settlement.Result
	require.NoError(t, json.Unmarshal(out.Bytes(), &again))
	require.Equal(t, result, again)
}
