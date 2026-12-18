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
