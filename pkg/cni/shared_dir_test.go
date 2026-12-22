package cni

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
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

func TestCreateShortSharedDirConcurrentKubeVirtCreation(t *testing.T) {
	mask := syscall.Umask(0o077)
	defer syscall.Umask(mask)
	base := t.TempDir()
	dir := filepath.Join(base, "a", "b", "short-driver")
	origin := filepath.Join(t.TempDir(), "origin")
	results := make(chan bool, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			created, err := createShortSharedDirAt(dir, origin, "kubevirt")
			require.NoError(t, err)
			results <- created
		})
	}
	wg.Wait()
	close(results)

	createdCount := 0
	for created := range results {
		if created {
			createdCount++
		}
	}
	require.Equal(t, 1, createdCount)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o777), info.Mode().Perm())
	for _, parent := range []string{filepath.Join(base, "a"), filepath.Join(base, "a", "b")} {
		info, err = os.Stat(parent)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o777), info.Mode().Perm())
	}
	info, err = os.Stat(filepath.Join(filepath.Dir(dir), ".short-shared-dir.lock"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o666), info.Mode().Perm())
}

func TestRemoveShortSharedDirPreservesKubeVirtDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "short-driver")
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, removeShortSharedDirAt(dir, "kubevirt"))
	_, err := os.Stat(dir)
	require.NoError(t, err)
}

func TestReleaseShortSharedDirMissingPathDoesNotCreateParents(t *testing.T) {
	mask := syscall.Umask(0o077)
	defer syscall.Umask(mask)
	base := t.TempDir()
	dir := filepath.Join(base, "a", "b", "short-driver")
	require.NoError(t, releaseShortSharedDirUser(dir, "owner"))
	_, err := os.Stat(filepath.Join(base, "a"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestShortSharedDirRefCountsKubeVirtUsers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "short-driver")
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, registerShortSharedDirUser(dir, "first"))
	require.NoError(t, registerShortSharedDirUser(dir, "second"))
	refsInfo, err := os.Stat(shortSharedDirRefsDir(dir))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o777), refsInfo.Mode().Perm())
	markerInfo, err := os.Stat(filepath.Join(shortSharedDirRefsDir(dir), "first"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), markerInfo.Mode().Perm())
	lockInfo, err := os.Stat(filepath.Join(filepath.Dir(dir), ".short-shared-dir.lock"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o666), lockInfo.Mode().Perm())
	require.NoError(t, releaseShortSharedDirUser(dir, "first"))
	_, err = os.Stat(dir)
	require.NoError(t, err)

	require.NoError(t, releaseShortSharedDirUser(dir, "second"))
	_, err = os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestFindShortSharedDirForUser(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "pod-uid", "volume")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, registerShortSharedDirUser(dir, "owner"))

	got, err := FindShortSharedDirForUser(base, "volume", "owner")
	require.NoError(t, err)
	require.Equal(t, dir, got)
}

func TestFindShortSharedDirForUserSelectsOldOwnerWithReplacement(t *testing.T) {
	base := t.TempDir()
	oldDir := filepath.Join(base, "old-pod-uid", "volume")
	newDir := filepath.Join(base, "new-pod-uid", "volume")
	require.NoError(t, os.MkdirAll(oldDir, 0o755))
	require.NoError(t, os.MkdirAll(newDir, 0o755))
	require.NoError(t, registerShortSharedDirUser(oldDir, "old-owner"))
	require.NoError(t, registerShortSharedDirUser(newDir, "new-owner"))

	got, err := FindShortSharedDirForUser(base, "volume", "old-owner")
	require.NoError(t, err)
	require.Equal(t, oldDir, got)
}
