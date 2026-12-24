package main

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/egoist/mygo"
)

var errLockHeld = errors.New("lock held")

// errMappingBusy is returned when another process holds the folder.
var errMappingBusy = errors.New("another GoFileServer Sync process is working on this folder, retry when it finishes")

// lockMappingFile takes the cross-process lock of one mapping. Go mutexes cover only this
// process; the desktop app and the CLI would otherwise reconcile the same files and history at once.
func lockMappingFile(id string) (func(), error) {
	if b, err := hex.DecodeString(id); err != nil || len(b) != 16 {
		return nil, errors.New("invalid mapping ID")
	}
	root, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "mappings")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, id+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := flockFile(f); err != nil {
		f.Close()
		if errors.Is(err, errLockHeld) {
			return nil, errMappingBusy
		}
		return nil, err
	}
	return func() { f.Close() }, nil // closing the file releases the lock
}

var errSyncRunning = errors.New("sync or account change in progress, retry when finished")

// tryLockMapping takes the in-process and cross-process locks without waiting.
func tryLockMapping(id string) (func(), error) {
	mu := mappingLock(id)
	if !mu.TryLock() {
		return nil, errSyncRunning
	}
	unlock, err := lockMappingFile(id)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	return func() { unlock(); mu.Unlock() }, nil
}
