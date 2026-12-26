package admission

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testDir(t *testing.T) string {
	t.Helper()
	// Short relative paths also fit Darwin's sockaddr_un.
	dir, err := os.MkdirTemp(".", "ops-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	return filepath.Join(dir, "control")
}

func TestControl(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	g := New(new(testNode))
	stop, err := g.serve(dir)
	require.NoError(t, err)
	defer stop()
	_, err = owned(dir, os.ModeDir|0700)
	require.NoError(t, err)
	_, err = owned(filepath.Join(dir, socketName), os.ModeSocket|0600)
	require.NoError(t, err)
	_, err = g.serve(dir)
	require.Error(t, err)
	call := func(state string, args ...string) {
		t.Helper()
		var out bytes.Buffer
		require.NoError(t, command(dir, args, &out))
		require.Equal(t, 1, bytes.Count(out.Bytes(), []byte("\n")))
		want, _ := json.Marshal(Status{ID: "boot", State: state})
		require.Equal(t, string(want)+"\n", out.String())
	}
	call("starting", "-drain-status")
	g.refresh(true, time.Now())
	for _, args := range [][]string{{"-drain", "stale"}, {"-drain", "boot\n"}, {"-drain-status", "boot"}, {"-drain"}, {"-restart"}} {
		var out bytes.Buffer
		require.Error(t, command(dir, args, &out))
		require.Empty(t, out.String())
		require.True(t, g.Ready())
	}
	call("ready", "-drain-status")
	call("drained", "-drain", "boot")
	call("drained", "-drain", "boot")
	call("drained", "-drain-status")
}

func TestStaleControl(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	require.NoError(t, os.Mkdir(dir, 0700))
	l, err := listen(dir)
	require.NoError(t, err)
	l.SetUnlinkOnClose(false)
	path := filepath.Join(dir, socketName)
	require.Error(t, clearStale(path))
	require.NoError(t, l.Close())
	stop, err := New(new(testNode)).serve(dir)
	require.NoError(t, err)
	stop()
	_, err = os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0600))
	_, err = New(new(testNode)).serve(dir)
	require.Error(t, err)
	data, err := os.ReadFile(filepath.Clean(path))
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
}

func TestUnsafeControl(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	require.NoError(t, os.Symlink(".", dir))
	g := New(new(testNode))
	_, err := g.serve(dir)
	require.Error(t, err)
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.Mkdir(dir, 0700))
	require.NoError(t, os.Symlink(".", filepath.Join(dir, socketName)))
	_, err = g.serve(dir)
	require.Error(t, err)
	require.Error(t, command(dir, []string{"-drain-status"}, io.Discard))
}

func TestRejectMalformedCommand(t *testing.T) {
	t.Parallel()
	g := New(new(testNode))
	g.refresh(true, time.Now())
	dir := testDir(t)
	stop, err := g.serve(dir)
	require.NoError(t, err)
	defer stop()
	valid := strconv.FormatInt(time.Now().Add(time.Second).UnixMilli(), 10) + " "
	for _, s := range []string{valid + "drain boot\nstatus\n", valid + "drain boot", valid + "stop\n", "0 drain boot\n"} {
		c, err := (&net.Dialer{}).DialContext(t.Context(), "unix", filepath.Join(dir, socketName))
		require.NoError(t, err)
		require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
		_, err = io.WriteString(c, s)
		require.NoError(t, err)
		require.NoError(t, c.(*net.UnixConn).CloseWrite())
		reply, err := io.ReadAll(c)
		require.NoError(t, c.Close())
		require.NoError(t, err)
		require.Empty(t, reply)
		require.True(t, g.Ready())
	}
}

func TestCommandFlags(t *testing.T) {
	t.Parallel()
	handled, err := Command([]string{"-conf", "config"}, io.Discard)
	require.False(t, handled)
	require.NoError(t, err)
	handled, err = Command([]string{"-drain-status", "-conf", "config"}, io.Discard)
	require.True(t, handled)
	require.Error(t, err)
}

func TestSchemaMode(t *testing.T) {
	const key = "PANTHEON_SCHEMA_MODE"
	t.Setenv(key, "")
	_, err := SchemaMode(true)
	require.Error(t, err)
	require.NoError(t, os.Unsetenv(key))
	for _, player := range []bool{true, false} {
		initMode, err := SchemaMode(player)
		require.NoError(t, err)
		require.False(t, initMode)
	}
	t.Setenv(key, "verify")
	initMode, err := SchemaMode(true)
	require.NoError(t, err)
	require.False(t, initMode)
	t.Setenv(key, "init")
	initMode, err = SchemaMode(true)
	require.NoError(t, err)
	require.True(t, initMode)
	_, err = SchemaMode(false)
	require.Error(t, err)
	t.Setenv(key, "repair")
	_, err = SchemaMode(true)
	require.Error(t, err)
}

func TestWrongModeLeftIntact(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	require.NoError(t, os.Mkdir(dir, 0500))
	_, err := New(new(testNode)).serve(dir)
	require.ErrorIs(t, err, errControl)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0500), info.Mode().Perm())
}
