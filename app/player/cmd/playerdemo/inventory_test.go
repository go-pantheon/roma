package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInventoryReload(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	repo := newMemoryUserRepo(newLocalNode("inventory"), false)
	var out bytes.Buffer
	require.NoError(t, runInventory(t.Context(), repo, &out))
	require.Contains(t, out.String(), "道具 3 从 10 个开始，20 秒、11+9 秒、19+1 秒重载后均为 12 个")
	require.Contains(t, out.String(), "满额扣料后第 9 秒为 99，第 10 秒为 100")
	require.Contains(t, out.String(), "Sub Pack 100 · 成功 · 道具 7，礼包 0")
	require.Contains(t, out.String(), "Sub Item 8 · 拒绝 · 道具 7，礼包 97")
	require.Contains(t, out.String(), "礼包 1 余额为 97。\nINVENTORY OK\n")
	require.Equal(t, 2, repo.ReleaseCount())
}
