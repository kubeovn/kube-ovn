package cni

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func shortSharedDirOwner(containerID, ifName, provider string) string {
	sum := sha256.Sum256([]byte(containerID + "\x00" + ifName + "\x00" + provider))
	return hex.EncodeToString(sum[:])
}

// ShortSharedDirOwner returns the stable reference marker name for an attachment.
func ShortSharedDirOwner(containerID, ifName, provider string) string {
	return shortSharedDirOwner(containerID, ifName, provider)
}

// FindShortSharedDirForUser locates a KubeVirt short directory from its persistent marker.
func FindShortSharedDirForUser(baseDir, volumeName, owner string) (string, error) {
	if volumeName == "" || filepath.Base(volumeName) != volumeName {
		return "", nil
	}
	matches, err := filepath.Glob(filepath.Join(baseDir, "*", volumeName))
	if err != nil {
		return "", err
	}
	for _, dir := range matches {
		if _, err = os.Stat(filepath.Join(shortSharedDirRefsDir(dir), owner)); err == nil {
			return dir, nil
		}
	}
	return "", nil
}

func shortSharedDirRefsDir(sharedDir string) string {
	sum := sha256.Sum256([]byte(sharedDir))
	return filepath.Join(filepath.Dir(sharedDir), fmt.Sprintf(".short-shared-refs-%x", sum[:16]))
}

func lockShortSharedDir(parent string) (*os.File, error) {
	_, statErr := os.Stat(parent)
	createdParent := os.IsNotExist(statErr)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return nil, fmt.Errorf("create short shared dir parent (%s): %w", parent, err)
	}
	if createdParent {
		if err := os.Chmod(parent, 0o777); err != nil {
			return nil, fmt.Errorf("chmod short shared dir parent (%s): %w", parent, err)
		}
	}
	lockPath := filepath.Join(parent, ".short-shared-dir.lock")
	_, statErr = os.Stat(lockPath)
	createdLock := os.IsNotExist(statErr)
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return nil, fmt.Errorf("open short shared dir lock: %w", err)
	}
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("lock short shared dir: %w", err)
	}
	if createdLock {
		if err = os.Chmod(lockPath, 0o666); err != nil {
			_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
			_ = lock.Close()
			return nil, fmt.Errorf("chmod short shared dir lock: %w", err)
		}
	}
	return lock, nil
}

func unlockShortSharedDir(lock *os.File) {
	_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	_ = lock.Close()
}

func ensureWorldTraversablePath(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	current := string(filepath.Separator)
	for part := range strings.SplitSeq(strings.TrimPrefix(absolute, current), current) {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, statErr := os.Stat(current)
		if os.IsNotExist(statErr) {
			if err = os.Mkdir(current, 0o777); err != nil && !os.IsExist(err) {
				return err
			}
			if err = os.Chmod(current, 0o777); err != nil {
				return err
			}
			continue
		}
		if statErr != nil {
			return statErr
		}
		if !info.IsDir() {
			return fmt.Errorf("path component %s is not a directory", current)
		}
	}
	return nil
}

func createShortSharedDirAt(newSharedDir, originSharedDir, socketConsumption string) (created bool, err error) {
	if err = ensureWorldTraversablePath(filepath.Dir(newSharedDir)); err != nil {
		return false, fmt.Errorf("createShortSharedDir: %w", err)
	}
	lock, err := lockShortSharedDir(filepath.Dir(newSharedDir))
	if err != nil {
		return false, fmt.Errorf("createShortSharedDir: %w", err)
	}
	defer unlockShortSharedDir(lock)
	return createShortSharedDirLocked(newSharedDir, originSharedDir, socketConsumption)
}

func createShortSharedDirWithUser(newSharedDir, originSharedDir, socketConsumption, owner string) (created bool, err error) {
	if err = ensureWorldTraversablePath(filepath.Dir(newSharedDir)); err != nil {
		return false, fmt.Errorf("createShortSharedDir: %w", err)
	}
	lock, err := lockShortSharedDir(filepath.Dir(newSharedDir))
	if err != nil {
		return false, fmt.Errorf("createShortSharedDir: %w", err)
	}
	defer unlockShortSharedDir(lock)
	created, err = createShortSharedDirLocked(newSharedDir, originSharedDir, socketConsumption)
	if err != nil {
		return false, err
	}
	if err = registerShortSharedDirUserUnlocked(newSharedDir, owner); err != nil {
		if created {
			_ = removeShortSharedDirUnlocked(newSharedDir)
		}
		return false, err
	}
	return created, nil
}

func createShortSharedDirLocked(newSharedDir, originSharedDir, socketConsumption string) (created bool, err error) {
	if _, err = os.Stat(newSharedDir); err != nil {
		if os.IsNotExist(err) {
			err = os.MkdirAll(newSharedDir, 0o777)
			if err != nil {
				return false, fmt.Errorf("createShortSharedDir: failed to create dir (%s): %w", newSharedDir, err)
			}
			created = true
			if err = os.Chmod(newSharedDir, 0o777); err != nil {
				return false, fmt.Errorf("createShortSharedDir: failed to chmod dir (%s): %w", newSharedDir, err)
			}
			if strings.Contains(newSharedDir, util.DefaultHostVhostuserBaseDir) {
				if err = unix.Mount(originSharedDir, newSharedDir, "", unix.MS_BIND, ""); err != nil {
					mountErr := err
					if cleanupErr := os.Remove(newSharedDir); cleanupErr != nil && !os.IsNotExist(cleanupErr) {
						return false, fmt.Errorf("createShortSharedDir: failed to bind mount: %w", errors.Join(mountErr, cleanupErr))
					}
					return false, fmt.Errorf("createShortSharedDir: failed to bind mount: %w", mountErr)
				}
			}
			return created, nil
		}
		return false, err
	}
	if socketConsumption != util.ConsumptionKubevirt {
		return false, fmt.Errorf("createShortSharedDir: shared directory %s already exists", newSharedDir)
	}
	return false, nil
}

func registerShortSharedDirUser(sharedDir, owner string) error {
	if err := ensureWorldTraversablePath(filepath.Dir(sharedDir)); err != nil {
		return err
	}
	lock, err := lockShortSharedDir(filepath.Dir(sharedDir))
	if err != nil {
		return err
	}
	defer unlockShortSharedDir(lock)
	return registerShortSharedDirUserUnlocked(sharedDir, owner)
}

func registerShortSharedDirUserUnlocked(sharedDir, owner string) error {
	refsDir := shortSharedDirRefsDir(sharedDir)
	if err := os.MkdirAll(refsDir, 0o777); err != nil {
		return err
	}
	if err := os.Chmod(refsDir, 0o777); err != nil {
		return err
	}
	marker := filepath.Join(refsDir, owner)
	if err := os.WriteFile(marker, []byte(owner), 0o600); err != nil {
		return err
	}
	return os.Chmod(marker, 0o600)
}

func releaseShortSharedDirUser(sharedDir, owner string) error {
	if _, err := os.Stat(sharedDir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	lock, err := lockShortSharedDir(filepath.Dir(sharedDir))
	if err != nil {
		return err
	}
	defer unlockShortSharedDir(lock)
	refsDir := shortSharedDirRefsDir(sharedDir)
	if err = os.Remove(filepath.Join(refsDir, owner)); err != nil && !os.IsNotExist(err) {
		return err
	}
	entries, err := os.ReadDir(refsDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(entries) != 0 {
		return nil
	}
	if err = os.Remove(refsDir); err != nil && !os.IsNotExist(err) {
		return err
	}
	if files, err := os.ReadDir(sharedDir); err == nil && len(files) != 0 {
		return nil
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	return removeShortSharedDirUnlocked(sharedDir)
}

func removeShortSharedDirAt(sharedDir, socketConsumption string) (err error) {
	if socketConsumption == util.ConsumptionKubevirt {
		// KubeVirt attachments share a fixed volume path and own its lifecycle.
		return nil
	}
	return removeShortSharedDirUnlocked(sharedDir)
}

func removeShortSharedDirUnlocked(sharedDir string) (err error) {
	if _, err = os.Stat(sharedDir); os.IsNotExist(err) {
		return nil
	}
	foundMount, err := mountinfo.Mounted(sharedDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !foundMount {
		if err = os.Remove(sharedDir); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err = unix.Unmount(sharedDir, 0); err != nil {
		return err
	}
	return os.Remove(sharedDir)
}
