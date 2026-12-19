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

package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newItem returns a cache item for the given path.
func newItem(path string) *Item {
	now := time.Now()
	return &Item{
		Path:      path,
		ModTime:   now,
		Size:      int64(len(path)),
		Digest:    "sha256:" + path,
		CreatedAt: now,
	}
}

// itemFile returns the file that stores the item of path. It does not use the
// code of the cache, so that a change of the file layout fails the tests.
func itemFile(dir, path string) string {
	sum := sha256.Sum256([]byte(path))
	return filepath.Join(dir, "modctl-cache", hex.EncodeToString(sum[:])+".json")
}

// makeOld sets the modification time of path to a time before the TTL.
func makeOld(t *testing.T, path string) {
	t.Helper()

	old := time.Now().Add(-TTL - time.Hour)
	require.NoError(t, os.Chtimes(path, old, old))
}

func TestGetPut(t *testing.T) {
	ctx := context.Background()
	c, err := New(t.TempDir())
	require.NoError(t, err)

	_, err = c.Get(ctx, "/model/missing")
	require.ErrorIs(t, err, ErrNotFound)

	want := newItem("/model/weights")
	require.NoError(t, c.Put(ctx, want))

	got, err := c.Get(ctx, want.Path)
	require.NoError(t, err)
	assert.Equal(t, want.Path, got.Path)
	assert.Equal(t, want.Digest, got.Digest)
	assert.Equal(t, want.Size, got.Size)
	assert.True(t, want.ModTime.Equal(got.ModTime))

	// Put replaces the item of the same path.
	update := newItem(want.Path)
	update.Digest = "sha256:update"
	require.NoError(t, c.Put(ctx, update))

	got, err = c.Get(ctx, want.Path)
	require.NoError(t, err)
	assert.Equal(t, update.Digest, got.Digest)

	// An expired item is not found.
	expired := newItem("/model/expired")
	expired.CreatedAt = time.Now().Add(-TTL - time.Minute)
	require.NoError(t, c.Put(ctx, expired))

	_, err = c.Get(ctx, expired.Path)
	require.ErrorIs(t, err, ErrNotFound)

	// A canceled context stops Get and Put.
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	_, err = c.Get(canceled, want.Path)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, c.Put(canceled, want), context.Canceled)
}

// TestPut_ConcurrentCallsKeepAllItems calls Put from many goroutines on one
// cache, as the build processor does. All items must be in the cache.
func TestPut_ConcurrentCallsKeepAllItems(t *testing.T) {
	const workers = 64

	ctx := context.Background()
	dir := t.TempDir()
	c, err := New(dir)
	require.NoError(t, err)

	var (
		wg      sync.WaitGroup
		putErrs atomic.Int64
		start   = make(chan struct{})
	)
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := c.Put(ctx, newItem(fmt.Sprintf("/model/file-%03d", i))); err != nil {
				putErrs.Add(1)
				t.Logf("Put: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.Zero(t, putErrs.Load(), "Put must not fail")

	found := 0
	for i := range workers {
		if _, err := c.Get(ctx, fmt.Sprintf("/model/file-%03d", i)); err == nil {
			found++
		}
	}
	assert.Equal(t, workers, found, "all items must be in the cache")

	// Put must not leave a temporary file.
	entries, err := os.ReadDir(filepath.Join(dir, "modctl-cache"))
	require.NoError(t, err)
	assert.Len(t, entries, workers)
	for _, entry := range entries {
		assert.True(t, strings.HasSuffix(entry.Name(), ".json"), entry.Name())
	}
}

// TestGetPut_ConcurrentCallsSeeCompleteItem mixes readers and writers on one
// cache. The writers also replace the item that the readers get. A reader
// must always find that item.
func TestGetPut_ConcurrentCallsSeeCompleteItem(t *testing.T) {
	const (
		seeds   = 200
		workers = 8
		seed    = "/seed/file-000"
	)

	ctx := context.Background()
	c, err := New(t.TempDir())
	require.NoError(t, err)

	for i := range seeds {
		require.NoError(t, c.Put(ctx, newItem(fmt.Sprintf("/seed/file-%03d", i))))
	}

	var (
		wg       sync.WaitGroup
		getErrs  atomic.Int64
		putErrs  atomic.Int64
		deadline = time.Now().Add(time.Second)
	)
	for w := range workers {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; time.Now().Before(deadline); i++ {
				path := seed
				if i%2 == 0 {
					path = fmt.Sprintf("/w%d/file-%d", w, i%50)
				}
				if err := c.Put(ctx, newItem(path)); err != nil {
					if putErrs.Add(1) == 1 {
						t.Logf("Put: %v", err)
					}
				}
			}
		}()
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				if _, err := c.Get(ctx, seed); err != nil {
					if getErrs.Add(1) == 1 {
						t.Logf("Get: %v", err)
					}
				}
			}
		}()
	}
	wg.Wait()

	assert.Zero(t, getErrs.Load(), "Get must always find the seed item")
	assert.Zero(t, putErrs.Load(), "Put must not fail")
}

// TestInstancesShareItems uses 2 cache instances on one directory, as 2
// modctl processes do. Each instance must find the items of the other.
func TestInstancesShareItems(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	first, err := New(dir)
	require.NoError(t, err)
	second, err := New(dir)
	require.NoError(t, err)

	fromFirst := newItem("/model/first")
	require.NoError(t, first.Put(ctx, fromFirst))
	fromSecond := newItem("/model/second")
	require.NoError(t, second.Put(ctx, fromSecond))

	got, err := second.Get(ctx, fromFirst.Path)
	require.NoError(t, err)
	assert.Equal(t, fromFirst.Digest, got.Digest)

	got, err = first.Get(ctx, fromSecond.Path)
	require.NoError(t, err)
	assert.Equal(t, fromSecond.Digest, got.Digest)
}

// TestGet_InvalidItemFile makes an item file that is not valid JSON. Get must
// report a cache miss, and the next Put must replace the file.
func TestGet_InvalidItemFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c, err := New(dir)
	require.NoError(t, err)

	want := newItem("/model/weights")
	require.NoError(t, c.Put(ctx, want))
	require.NoError(t, os.WriteFile(
		itemFile(dir, want.Path),
		[]byte(`{"path":"/model/weights","digest":"sha256:o`),
		0o600,
	))

	_, err = c.Get(ctx, want.Path)
	require.ErrorIs(t, err, ErrNotFound)

	require.NoError(t, c.Put(ctx, want))

	got, err := c.Get(ctx, want.Path)
	require.NoError(t, err)
	assert.Equal(t, want.Digest, got.Digest)
}

// TestGet_ItemFileOfDifferentPath puts the item of one path into the item
// file of a different path. Get must not return that item.
func TestGet_ItemFileOfDifferentPath(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c, err := New(dir)
	require.NoError(t, err)

	other := newItem("/model/other")
	require.NoError(t, c.Put(ctx, other))

	data, err := os.ReadFile(itemFile(dir, other.Path))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(itemFile(dir, "/model/weights"), data, 0o600))

	_, err = c.Get(ctx, "/model/weights")
	require.ErrorIs(t, err, ErrNotFound)
}

// TestNew_RemovesOldFiles checks that New removes the item files and the
// temporary files that are older than the TTL, and keeps all other entries.
func TestNew_RemovesOldFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c, err := New(dir)
	require.NoError(t, err)

	fresh := newItem("/model/fresh")
	require.NoError(t, c.Put(ctx, fresh))
	old := newItem("/model/old")
	require.NoError(t, c.Put(ctx, old))
	makeOld(t, itemFile(dir, old.Path))

	cacheDir := filepath.Join(dir, "modctl-cache")
	freshTemp := filepath.Join(cacheDir, "fresh.json.1.tmp")
	require.NoError(t, os.WriteFile(freshTemp, []byte("{"), 0o600))
	oldTemp := filepath.Join(cacheDir, "old.json.1.tmp")
	require.NoError(t, os.WriteFile(oldTemp, []byte("{"), 0o600))
	makeOld(t, oldTemp)
	oldDir := filepath.Join(cacheDir, "directory")
	require.NoError(t, os.Mkdir(oldDir, 0o700))
	makeOld(t, oldDir)

	c, err = New(dir)
	require.NoError(t, err)

	assert.NoFileExists(t, itemFile(dir, old.Path))
	assert.NoFileExists(t, oldTemp)
	assert.FileExists(t, freshTemp)
	assert.DirExists(t, oldDir)

	got, err := c.Get(ctx, fresh.Path)
	require.NoError(t, err)
	assert.Equal(t, fresh.Digest, got.Digest)
}

// TestNew_RejectsDirectoryOfOtherUsers checks that New does not use a cache
// directory that other users can access.
func TestNew_RejectsDirectoryOfOtherUsers(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "modctl-cache")
	require.NoError(t, os.Mkdir(cacheDir, 0o700))
	require.NoError(t, os.Chmod(cacheDir, 0o755))

	_, err := New(dir)
	require.Error(t, err)

	require.NoError(t, os.Chmod(cacheDir, 0o700))
	_, err = New(dir)
	require.NoError(t, err)
}

// TestCheckPrivate_RejectsDirectoryOfAnotherOwner checks the owner rule with a
// directory of the operating system that has mode 0700 and a different owner.
// A test cannot create such a directory without more privileges.
func TestCheckPrivate_RejectsDirectoryOfAnotherOwner(t *testing.T) {
	var dir string
	for _, candidate := range []string{"/root", "/var/lib/private", "/var/root"} {
		info, err := os.Lstat(candidate)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
			continue
		}

		if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
			dir = candidate
			break
		}
	}

	if dir == "" {
		t.Skip("found no directory with mode 0700 and a different owner")
	}

	err := checkPrivate(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be owned by the current user")
}
