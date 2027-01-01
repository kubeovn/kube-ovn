// Package state durably replaces files on a node-local filesystem.
package state

import (
	"os"
	"path/filepath"
)

const (
	PrivateFileMode = 0o600
	PrivateDirMode  = 0o700
)

func Write(path string, data []byte, mode os.FileMode) error {
	return publish(path, data, mode, os.Rename)
}

// Create publishes a complete file only if the destination is still absent.
func Create(path string, data []byte, mode os.FileMode) error {
	return publish(path, data, mode, os.Link)
}

func publish(path string, data []byte, mode os.FileMode, install func(string, string) error) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := os.CreateTemp(dir.Name(), ".fabric-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = install(f.Name(), path); err != nil {
		return err
	}
	return dir.Sync()
}
