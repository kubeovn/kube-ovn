package cni

import (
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

func createShortSharedDirAt(newSharedDir, originSharedDir, socketConsumption string) (created bool, err error) {
	mask := syscall.Umask(0)
	defer syscall.Umask(mask)
	parent := filepath.Dir(newSharedDir)
	if err = os.MkdirAll(parent, 0o777); err != nil {
		return false, fmt.Errorf("createShortSharedDir: failed to create parent dir (%s): %w", parent, err)
	}
	lock, err := os.OpenFile(filepath.Join(parent, ".short-shared-dir.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, fmt.Errorf("createShortSharedDir: failed to open lock: %w", err)
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return false, fmt.Errorf("createShortSharedDir: failed to lock: %w", err)
	}
	defer func() { _ = unix.Flock(int(lock.Fd()), unix.LOCK_UN) }()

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

func removeShortSharedDirAt(sharedDir, socketConsumption string) (err error) {
	if _, err = os.Stat(sharedDir); os.IsNotExist(err) {
		return nil
	}
	if socketConsumption == util.ConsumptionKubevirt {
		files, err := os.ReadDir(sharedDir)
		if err != nil {
			return fmt.Errorf("read file from dpdk share dir error: %w", err)
		}
		if len(files) != 0 {
			return nil
		}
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
