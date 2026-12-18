package cni

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRemoveShortSharedDirRemovesUnmountedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "short-driver")
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, removeShortSharedDirAt(dir, ""))
	_, err := os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestCreateShortSharedDirReportsWhetherItCreatedKubeVirtDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "short-driver")
	created, err := createShortSharedDirAt(dir, filepath.Join(t.TempDir(), "origin"), "kubevirt")
	require.NoError(t, err)
	require.True(t, created)

	created, err = createShortSharedDirAt(dir, filepath.Join(t.TempDir(), "origin"), "kubevirt")
	require.NoError(t, err)
	require.False(t, created)
}
