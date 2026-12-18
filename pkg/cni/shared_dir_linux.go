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
	"syscall"

	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func shortSharedDirOwner(containerID, ifName, provider string) string {
	sum := sha256.Sum256([]byte(containerID + "\x00" + ifName + "\x00" + provider))
	return hex.EncodeToString(sum[:])
}

func shortSharedDirRefsDir(sharedDir string) string {
	sum := sha256.Sum256([]byte(sharedDir))
	return filepath.Join(filepath.Dir(sharedDir), fmt.Sprintf(".short-shared-refs-%x", sum[:16]))
}

func lockShortSharedDir(parent string) (*os.File, error) {
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return nil, fmt.Errorf("create short shared dir parent (%s): %w", parent, err)
	}
	lock, err := os.OpenFile(filepath.Join(parent, ".short-shared-dir.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open short shared dir lock: %w", err)
	}
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("lock short shared dir: %w", err)
	}
	return lock, nil
}

func unlockShortSharedDir(lock *os.File) {
	_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	_ = lock.Close()
}

func createShortSharedDirAt(newSharedDir, originSharedDir, socketConsumption string) (created bool, err error) {
	mask := syscall.Umask(0)
	defer syscall.Umask(mask)
	parent := filepath.Dir(newSharedDir)
	lock, err := lockShortSharedDir(parent)
	if err != nil {
		return false, fmt.Errorf("createShortSharedDir: %w", err)
	}
	defer unlockShortSharedDir(lock)

	if _, err = os.Stat(newSharedDir); err != nil {
		if os.IsNotExist(err) {
			err = os.MkdirAll(newSharedDir, 0o777)
			if err != nil {
				return false, fmt.Errorf("createShortSharedDir: failed to create dir (%s): %w", newSharedDir, err)
			}
			created = true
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
	lock, err := lockShortSharedDir(filepath.Dir(sharedDir))
	if err != nil {
		return err
	}
	defer unlockShortSharedDir(lock)
	refsDir := shortSharedDirRefsDir(sharedDir)
	if err = os.MkdirAll(refsDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(refsDir, owner), []byte(owner), 0o600)
}

func releaseShortSharedDirUser(sharedDir, owner string) error {
	lock, err := lockShortSharedDir(filepath.Dir(sharedDir))
	if err != nil {
		return err
	}
	defer unlockShortSharedDir(lock)
	refsDir := shortSharedDirRefsDir(sharedDir)
	_ = os.Remove(filepath.Join(refsDir, owner))
	entries, err := os.ReadDir(refsDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(entries) != 0 {
		return nil
	}
	_ = os.Remove(refsDir)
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
