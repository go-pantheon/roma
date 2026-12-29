package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const sourceCatalog = "../../../../gen/gamedata/json"

var loadTestCatalog = sync.OnceValue(func() error { return loadCatalog(sourceCatalog) })

func TestUnlockRecovery(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	repo := newMemoryUserRepo(newLocalNode("unlock"), false)
	var out bytes.Buffer
	require.NoError(t, runUnlock(t.Context(), repo, &out))
	require.Contains(t, out.String(), "还差 1 份")
	require.Contains(t, out.String(), "升级失败，未扣料")
	require.Contains(t, out.String(), "角色 1 升到 2 级")
	require.True(t, strings.HasSuffix(out.String(), "\nUNLOCKED 17 2\n"))
	s := repo.Snapshot()
	require.Equal(t, 2, s.acquires)
	require.Equal(t, 2, s.releases)
	require.False(t, s.held)
	require.Equal(t, s.lastToken, s.releaseToken)
	require.Equal(t, int64(2), s.lastToken.Epoch)
	doc, err := repo.Doc()
	require.NoError(t, err)
	require.Equal(t, s.version, doc["version"])
	require.Equal(t, false, doc["initializing"])
	modules := doc["modules"].(bson.M)
	heroes := modules["hero"].(bson.M)["hero_list"].(bson.M)["heroes"].(bson.M)
	require.Len(t, heroes, 2)
	require.Contains(t, heroes, "1")
	require.Contains(t, heroes, "2")
	items := modules["storage"].(bson.M)["storage"].(bson.M)["items"].(bson.M)
	require.Equal(t, int64(0), items["5"])
	require.Equal(t, int64(0), items["3"])
	require.Equal(t, int64(0), items["4"])
	require.Equal(t, int64(2), heroes["1"].(bson.M)["level"])
}

func TestUnlockCLI(t *testing.T) {
	t.Parallel()
	if os.Getenv("ROMA_TEST_UNLOCK_ENTRY") == "1" {
		os.Args = []string{"roma-player", "--unlock"}
		main()
		return
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	require.NoError(t, err)
	bin := filepath.Join(dir, "roma-player")
	require.NoError(t, os.Link(exe, bin))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	invoke := func() (string, error) {
		cmd := exec.CommandContext(ctx, bin, "-test.run=^TestUnlockCLI$")
		cmd.Env = append(os.Environ(), "ROMA_TEST_UNLOCK_ENTRY=1")
		data, err := cmd.CombinedOutput()
		return string(data), err
	}
	out, err := invoke()
	require.Error(t, err)
	require.Contains(t, out, "catalog")
	require.NotContains(t, out, "panic:")
	require.NotContains(t, out, "UNLOCKED")
	catalog := filepath.Join(dir, "catalog")
	require.NoError(t, os.CopyFS(catalog, os.DirFS(sourceCatalog)))
	out, err = invoke()
	require.NoError(t, err, out)
	require.Contains(t, out, "\nUNLOCKED 17 2\n")
	require.NoError(t, os.Remove(filepath.Join(catalog, "ResourceItem.json")))
	out, err = invoke()
	require.Error(t, err)
	require.Contains(t, out, "ResourceItem.json")
	require.NotContains(t, out, "panic:")
	require.NotContains(t, out, "UNLOCKED")
}

func TestUnlockNoCreationOnReload(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	repo := newMemoryUserRepo(newLocalNode("empty"), false)
	_, err := unlockGeneration(t.Context(), repo, repoSnapshot{exists: true, version: 1}, io.Discard)
	require.ErrorIs(t, err, ownership.ErrMissing)
	require.Zero(t, repo.Snapshot())
}

func TestUnlockRejectsInvalidRelease(t *testing.T) {
	t.Parallel()
	node := newLocalNode("node")
	tok := ownership.Token{Epoch: 1, BootID: "node", ActivationID: "a"}
	s := repoSnapshot{acquires: 1, releases: 1, saves: 4, version: 4, lastToken: tok, releaseToken: tok, exists: true}
	require.NoError(t, checkRelease(node, repoSnapshot{}, s))
	prev := s
	s.acquires++
	s.releases++
	s.lastToken.Epoch++
	s.lastToken.ActivationID = "b"
	s.releaseToken = s.lastToken
	require.NoError(t, checkRelease(node, prev, s))
	for _, mutate := range []func(*repoSnapshot){
		func(s *repoSnapshot) { s.releases-- },
		func(s *repoSnapshot) { s.held = true },
		func(s *repoSnapshot) { s.releaseToken = prev.lastToken },
		func(s *repoSnapshot) { s.saves++; s.version++ },
		func(s *repoSnapshot) { s.version-- },
	} {
		bad := s
		mutate(&bad)
		require.Error(t, checkRelease(node, prev, bad))
	}
}

func TestUnlockTrace(t *testing.T) {
	t.Parallel()
	want := []uint64{5, 6, 0}
	for _, trace := range []unlockTrace{
		{events: want, balances: want, heroes: []int64{2, 2}},
		{events: want, balances: want},
		{events: want, balances: []uint64{5, 0, 6}, heroes: []int64{2}},
		{events: want[:2], balances: want, heroes: []int64{2}},
		{events: want, balances: want, heroes: []int64{2}, err: errors.New("bad push")},
	} {
		require.Error(t, trace.check(want, []int64{2}))
	}
}

func TestUnlockDamagedSave(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	for _, tc := range []struct {
		name   string
		damage func(*memoryUserRepo)
		want   string
	}{
		{"missing_zero_balance", func(r *memoryUserRepo) {
			storage := r.doc["modules"].(bson.M)["storage"].(bson.M)["storage"].(bson.M)
			delete(storage["items"].(bson.M), "5")
		}, "零余额"},
		{"missing_hero", func(r *memoryUserRepo) {
			list := r.doc["modules"].(bson.M)["hero"].(bson.M)["hero_list"].(bson.M)
			delete(list["heroes"].(bson.M), "2")
		}, "角色列表"},
		{"lost_upgrade", func(r *memoryUserRepo) {
			list := r.doc["modules"].(bson.M)["hero"].(bson.M)["hero_list"].(bson.M)
			list["heroes"].(bson.M)["1"].(bson.M)["level"] = int64(1)
		}, "等级"},
		{"wrong_version", func(r *memoryUserRepo) {
			r.version++
			r.doc["version"] = r.version
		}, "重载版本"},
		{"fenced_release", func(r *memoryUserRepo) {
			r.version++
		}, ownership.ErrFenced.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := newMemoryUserRepo(newLocalNode("damaged"), false)
			first, err := unlockGeneration(t.Context(), repo, repoSnapshot{}, io.Discard)
			require.NoError(t, err)
			tc.damage(repo)
			_, err = unlockGeneration(t.Context(), repo, first, io.Discard)
			require.ErrorContains(t, err, tc.want)
			s := repo.Snapshot()
			require.Equal(t, first.saves, s.saves)
			if errors.Is(err, ownership.ErrFenced) {
				require.True(t, s.held)
				require.Equal(t, 1, s.releases)
			} else {
				require.False(t, s.held)
				require.Equal(t, 2, s.releases)
			}
		})
	}
}
