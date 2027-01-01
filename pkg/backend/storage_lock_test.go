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
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	godigest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/modelpack/modctl/test/helpers"
	storageMock "github.com/modelpack/modctl/test/mocks/storage"
)

func TestStorageLock_SharedLocks_DoNotWait(t *testing.T) {
	b := &backend{storageDir: t.TempDir()}

	unlockWrite, err := b.lockStorageCreateDir(context.Background())
	require.NoError(t, err)
	defer unlockWrite()

	unlockRead, err := b.lockStorage(context.Background())
	require.NoError(t, err)
	defer unlockRead()
}

func TestStorageLock_Prune_ReturnsErrStorageInUse(t *testing.T) {
	b := &backend{storageDir: t.TempDir()}

	unlock, err := b.lockStorageCreateDir(context.Background())
	require.NoError(t, err)

	_, err = b.lockStorageForPrune()
	require.ErrorIs(t, err, ErrStorageInUse)

	// A second prune gets the same error while the first prune has the lock.
	unlock()
	unlockPrune, err := b.lockStorageForPrune()
	require.NoError(t, err)
	_, err = b.lockStorageForPrune()
	require.ErrorIs(t, err, ErrStorageInUse)

	unlockPrune()
	unlockPrune, err = b.lockStorageForPrune()
	require.NoError(t, err)
	unlockPrune()
}

func TestStorageLock_Operation_WaitsForPrune(t *testing.T) {
	b := &backend{storageDir: t.TempDir()}

	unlockPrune, err := b.lockStorageForPrune()
	require.NoError(t, err)

	locked := make(chan error, 1)
	go func() {
		unlock, err := b.lockStorageCreateDir(context.Background())
		if err == nil {
			unlock()
		}
		locked <- err
	}()

	select {
	case err := <-locked:
		t.Fatalf("the operation did not wait for prune, err = %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	unlockPrune()
	select {
	case err := <-locked:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the operation did not get the lock after prune released it")
	}
}

func TestStorageLock_Wait_StopsWhenContextEnds(t *testing.T) {
	b := &backend{storageDir: t.TempDir()}

	unlockPrune, err := b.lockStorageForPrune()
	require.NoError(t, err)
	defer unlockPrune()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err = b.lockStorage(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestStorageLock_StorageDirDoesNotExist(t *testing.T) {
	storageDir := filepath.Join(t.TempDir(), "storage")
	b := &backend{storageDir: storageDir}

	// An operation that reads does not create the directory.
	unlock, err := b.lockStorage(context.Background())
	require.NoError(t, err)
	unlock()
	require.NoDirExists(t, storageDir)

	unlock, err = b.lockStorageForPrune()
	require.NoError(t, err)
	unlock()
	require.NoDirExists(t, storageDir)

	// An operation that can be the first one creates the directory and the
	// lock file.
	unlock, err = b.lockStorageCreateDir(context.Background())
	require.NoError(t, err)
	defer unlock()

	info, err := os.Stat(filepath.Join(storageDir, storageLockFile))
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the lock file is not private")
	}
}

func TestStorageLock_NoStorageDir_TakesNoLock(t *testing.T) {
	b := &backend{}

	unlock, err := b.lockStorageCreateDir(context.Background())
	require.NoError(t, err)
	unlock()

	unlock, err = b.lockStorageForPrune()
	require.NoError(t, err)
	unlock()
}

// TestStorageLock_LockFileNotAvailable_Continues makes sure that an operation
// continues without the lock if it cannot create the lock file.
func TestStorageLock_LockFileNotAvailable_Continues(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the test needs a directory that the user cannot write to")
	}

	storageDir := t.TempDir()
	require.NoError(t, os.Chmod(storageDir, 0o555))
	defer func() { _ = os.Chmod(storageDir, 0o755) }()

	b := &backend{storageDir: storageDir}
	unlock, err := b.lockStorage(context.Background())
	require.NoError(t, err)
	unlock()

	unlock, err = b.lockStorageForPrune()
	require.NoError(t, err)
	unlock()

	require.NoFileExists(t, filepath.Join(storageDir, storageLockFile))
}

func TestPrune_StorageInUse_DoesNotChangeStorage(t *testing.T) {
	store := storageMock.NewStorage(t)
	b := &backend{store: store, storageDir: t.TempDir()}

	unlock, err := b.lockStorageCreateDir(context.Background())
	require.NoError(t, err)

	err = b.Prune(context.Background(), false, false)
	require.ErrorIs(t, err, ErrStorageInUse)
	store.AssertNotCalled(t, "PerformGC", mock.Anything, mock.Anything, mock.Anything)
	store.AssertNotCalled(t, "PerformPurgeUploads", mock.Anything, mock.Anything)

	unlock()
	store.On("PerformGC", mock.Anything, false, false).Return(nil).Once()
	store.On("PerformPurgeUploads", mock.Anything, false).Return(nil).Once()
	require.NoError(t, b.Prune(context.Background(), false, false))
}

// addArtifactForStorage adds an artifact with 2 layers to the mock registry and
// returns the repository, the tag and the digests of the layers. The manifest
// has schema version 2, which the storage requires.
func addArtifactForStorage(t *testing.T, mr *helpers.MockRegistry) (string, string, []string) {
	t.Helper()

	const repo, tag = "test/model", "latest"

	descriptor := func(mediaType string, content []byte) ocispec.Descriptor {
		return ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    godigest.Digest(mr.AddBlob(content)),
			Size:      int64(len(content)),
		}
	}

	layers := []ocispec.Descriptor{
		descriptor(ocispec.MediaTypeImageLayer, []byte("the content of layer 0")),
		descriptor(ocispec.MediaTypeImageLayer, []byte("the content of layer 1")),
	}
	manifest := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    descriptor(ocispec.MediaTypeImageConfig, []byte("{}")),
		Layers:    layers,
	}
	mr.AddManifest(repo+":"+tag, manifest)
	addManifestWithDigestKey(t, mr, repo, manifest)

	return repo, tag, []string{layers[0].Digest.String(), layers[1].Digest.String()}
}

// holdLayerHooks holds the pull of 1 layer until the test releases it.
type holdLayerHooks struct {
	digest  string
	release <-chan struct{}
}

func (h *holdLayerHooks) BeforePullLayer(desc ocispec.Descriptor, _ ocispec.Manifest) bool {
	if desc.Digest.String() == h.digest {
		<-h.release
	}

	return false
}

func (h *holdLayerHooks) AfterPullLayer(ocispec.Descriptor, bool, error) {}

// TestPrune_DuringPull_DoesNotRemovePulledBlobs runs Prune while a pull has
// stored a layer and not yet the manifest. Without the lock, Prune removes
// that layer, and the pull fails when it stores the manifest.
func TestPrune_DuringPull_DoesNotRemovePulledBlobs(t *testing.T) {
	// The time limit stops the retry of the pull if the test fails.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	mr := helpers.NewMockRegistry()
	defer mr.Close()

	repo, tag, digests := addArtifactForStorage(t, mr)
	target := mr.Host() + "/" + repo + ":" + tag
	ref, err := ParseReference(target)
	require.NoError(t, err)
	storageRepo := ref.Repository()

	created, err := New(t.TempDir())
	require.NoError(t, err)
	b := created.(*backend)

	// The pull stores the first layer and then waits before the second layer.
	release := make(chan struct{})
	cfg := newPullConfig()
	cfg.Hooks = &holdLayerHooks{digest: digests[1], release: release}

	pullDone := make(chan error, 1)
	go func() { pullDone <- b.Pull(ctx, target, cfg) }()

	require.Eventually(t, func() bool {
		exists, err := b.store.StatBlob(ctx, storageRepo, digests[0])
		return err == nil && exists
	}, 10*time.Second, 10*time.Millisecond, "the pull did not store the first layer")

	pruneErr := b.Prune(ctx, false, false)
	close(release)
	pullErr := <-pullDone

	assert.ErrorIs(t, pruneErr, ErrStorageInUse)
	require.NoError(t, pullErr, "the pull failed after prune ran at the same time")

	// After the pull, prune gets the lock, and it keeps the tagged artifact.
	require.NoError(t, b.Prune(ctx, false, false))
	for _, digest := range digests {
		exists, err := b.store.StatBlob(ctx, storageRepo, digest)
		require.NoError(t, err)
		assert.True(t, exists, "layer %s is not in the storage", digest)
	}

	artifacts, err := b.List(ctx)
	require.NoError(t, err)
	assert.Len(t, artifacts, 1)
}
