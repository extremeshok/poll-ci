package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// Publish a complete, private file in a single rename. Each writer gets a
// unique scratch file, so even a stale .tmp symlink cannot redirect a write.
func writeJSONFile(path string, v any) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".poll-ci-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(v); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func newID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Keep the descriptor open until shutdown. Container paths often look
// identical across independent volumes on one Docker daemon. The ID lives
// with the state volume so only its owner can reclaim orphaned containers.
func lockState(path string) (*os.File, string, error) {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, "", err
	}
	fail := func(err error) (*os.File, string, error) {
		f.Close()
		return nil, "", err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = fmt.Errorf("another watcher owns %s", path)
		}
		return fail(err)
	}
	data, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil {
		return fail(err)
	}
	id := string(data)
	if id == "" {
		id = newID()
		if _, err := f.WriteString(id); err != nil {
			return fail(err)
		}
		if err := f.Sync(); err != nil {
			return fail(err)
		}
	}
	if _, err := hex.DecodeString(id); err != nil || len(id) != 32 {
		return fail(fmt.Errorf("invalid instance ID in %s.lock", path))
	}
	return f, id, nil
}

// A recently updated file alone doesn't prove the watcher survived. Take a
// shared, nonblocking probe of its exclusive lock without creating anything.
func watcherActive(path string) (bool, error) {
	f, err := os.OpenFile(path+".lock", os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}
