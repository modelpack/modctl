/*
 *     Copyright 2025 The ModelPack Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package backend

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"github.com/sirupsen/logrus"
)

// ErrStorageInUse is the error that Prune returns when a different operation
// uses the storage directory.
var ErrStorageInUse = errors.New("the storage directory is in use by a different modctl operation")

const (
	// storageLockFile is the name of the lock file in the storage directory.
	storageLockFile = "modctl.lock"

	// storageLockRetryDelay is the time between 2 attempts to get the shared
	// lock while Prune holds the exclusive lock.
	storageLockRetryDelay = 100 * time.Millisecond

	// storageDirMode is the mode that the storage driver uses when it creates
	// a directory. The umask of the process limits it.
	storageDirMode = 0o777
)

// The storage lock prevents that Prune removes the data of an operation that
// is in progress. Prune removes each blob that no manifest refers to, and an
// operation that writes an artifact stores the manifest last.
//
//   - Prune holds the exclusive lock. If the lock is not free, Prune returns
//     ErrStorageInUse immediately, because the other operation can take hours.
//   - Each other operation that uses the storage directory holds the shared
//     lock. These operations can run at the same time. If Prune holds the
//     lock, the operation waits, because Prune is short.
//
// Each call opens its own handle of the lock file. Thus the lock also
// separates 2 operations in 1 process, which a library caller can start.
//
// If the lock file cannot be opened or the file system has no lock support,
// the operation writes a warning to the log and continues without the lock,
// as it did before the lock existed.

// noUnlock is the unlock function of an operation that holds no lock.
func noUnlock() {}

// lockStorage takes the shared lock for an operation that uses data that is
// already in the storage directory. It does not create the storage directory.
// The caller must call the returned function when the operation ends.
func (b *backend) lockStorage(ctx context.Context) (func(), error) {
	return b.lockStorageShared(ctx, false)
}

// lockStorageCreateDir takes the shared lock for an operation that can be the
// first one to write to the storage directory. It creates the storage
// directory if necessary. The caller must call the returned function when the
// operation ends.
func (b *backend) lockStorageCreateDir(ctx context.Context) (func(), error) {
	return b.lockStorageShared(ctx, true)
}

func (b *backend) lockStorageShared(ctx context.Context, createDir bool) (func(), error) {
	lock := b.newStorageLock(createDir)
	if lock == nil {
		return noUnlock, nil
	}

	locked, err := lock.TryRLock()
	if err == nil && !locked {
		// Only Prune holds the exclusive lock, and Prune is short.
		logrus.Infof("backend: waiting for the lock of the storage directory %s", b.storageDir)
		fmt.Fprintf(
			os.Stderr,
			"Waiting for modctl prune to release the storage directory %s\n",
			b.storageDir,
		)

		locked, err = lock.TryRLockContext(ctx, storageLockRetryDelay)
	}

	switch {
	case locked:
		return unlockFunc(lock), nil
	case ctx.Err() != nil:
		_ = lock.Close()
		return nil, fmt.Errorf("failed to wait for the storage lock: %w", ctx.Err())
	default:
		return b.continueWithoutLock(lock, err), nil
	}
}

// lockStorageForPrune takes the exclusive lock. It returns ErrStorageInUse if
// a different operation holds the lock.
func (b *backend) lockStorageForPrune() (func(), error) {
	lock := b.newStorageLock(false)
	if lock == nil {
		return noUnlock, nil
	}

	locked, err := lock.TryLock()
	if err != nil {
		return b.continueWithoutLock(lock, err), nil
	}

	if !locked {
		_ = lock.Close()
		return nil, ErrStorageInUse
	}

	return unlockFunc(lock), nil
}

// newStorageLock returns a new handle of the lock file. It returns nil if the
// backend has no storage directory, or if the storage directory does not
// exist and createDir is false. An operation that only reads has nothing to
// protect in that condition, and it must not create the directory.
func (b *backend) newStorageLock(createDir bool) *flock.Flock {
	if b.storageDir == "" {
		return nil
	}

	if createDir {
		if err := os.MkdirAll(b.storageDir, storageDirMode); err != nil {
			logrus.Warnf("backend: failed to create storage directory %s: %v", b.storageDir, err)
			return nil
		}
	} else if _, err := os.Stat(b.storageDir); err != nil {
		return nil
	}

	// The lock file has no data. Only its owner can open it, so that a
	// different user cannot hold the lock.
	return flock.New(filepath.Join(b.storageDir, storageLockFile))
}

// continueWithoutLock records that the operation runs without the lock.
func (b *backend) continueWithoutLock(lock *flock.Flock, err error) func() {
	_ = lock.Close()
	logrus.Warnf(
		"backend: failed to lock storage directory %s, the operation continues without the lock: %v",
		b.storageDir,
		err,
	)

	return noUnlock
}

// unlockFunc returns the function that releases the lock and closes the handle.
func unlockFunc(lock *flock.Flock) func() {
	return func() {
		if err := lock.Close(); err != nil {
			logrus.Warnf("backend: failed to release the lock of the storage directory: %v", err)
		}
	}
}
