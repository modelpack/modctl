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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	// TTL is the time-to-live for cached items.
	TTL = 24 * time.Hour

	// dirName is the name of the cache directory in the storage directory.
	dirName = "modctl-cache"
)

// ErrNotFound is returned when an item is not found in the cache.
var ErrNotFound = errors.New("item not found")

// Cache is the interface for caching file related information.
type Cache interface {
	// Get retrieves an item from the cache.
	Get(ctx context.Context, path string) (*Item, error)

	// Put inserts or updates an item in the cache.
	Put(ctx context.Context, item *Item) error
}

// Item represents a cached file item.
type Item struct {
	// Path is the absolute path of the file.
	Path string `json:"path"`

	// ModTime is the last modification time of the file.
	ModTime time.Time `json:"mod_time"`

	// Size is the size of the file in bytes.
	Size int64 `json:"size"`

	// Digest is the SHA-256 digest of the file.
	Digest string `json:"digest"`

	// CreatedAt is the time when the item was created.
	CreatedAt time.Time `json:"created_at"`
}

// cache is the implementation of the Cache interface.
//
// It stores each item in its own file. Put writes a temporary file and renames
// it to the item file, so Get always reads the full contents of one Put. No
// call changes data that a different call uses, so the goroutines and the
// processes that share the cache directory need no lock.
type cache struct {
	// dir is the directory where the cache items are stored.
	dir string
}

// New creates a new cache instance.
func New(storageDir string) (Cache, error) {
	c := &cache{
		dir: filepath.Join(storageDir, dirName),
	}

	// Ensure cache directory exists.
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return nil, err
	}

	// The storage directory can be a directory that all users can write. Use
	// the cache directory only if no other user can put items into it.
	if err := checkPrivate(c.dir); err != nil {
		return nil, err
	}

	c.prune()
	return c, nil
}

// checkPrivate returns an error if dir is not a directory that only the
// current user can access.
func checkPrivate(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}

	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("cache directory %s must be a directory with mode 0700", dir)
	}

	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("cache directory %s must be owned by the current user", dir)
	}

	return nil
}

// itemPath returns the path to the file that stores the item of path.
func (c *cache) itemPath(path string) string {
	sum := sha256.Sum256([]byte(path))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:])+".json")
}

// prune removes the files in the cache directory that are older than TTL.
// These are the expired items and the temporary files of stopped processes.
func (c *cache) prune() {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		logrus.Warnf("cache: failed to read the cache directory %s: %s", c.dir, err)
		return
	}

	now := time.Now()
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= TTL {
			continue
		}

		path := filepath.Join(c.dir, entry.Name())
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			logrus.Warnf("cache: failed to remove the expired file %s: %s", path, err)
		}
	}
}

// Get retrieves an item from the cache.
func (c *cache) Get(ctx context.Context, path string) (*Item, error) {
	// Check context before reading.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	itemPath := c.itemPath(path)
	data, err := os.ReadFile(itemPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	// A file that is not valid JSON has no item that can be used. The next
	// Put replaces the file.
	var item Item
	if err := json.Unmarshal(data, &item); err != nil {
		logrus.Warnf("cache: ignore the invalid item file %s: %s", itemPath, err)
		return nil, ErrNotFound
	}

	// If the item is for a different path or is expired, return not found.
	if item.Path != path || time.Since(item.CreatedAt) > TTL {
		return nil, ErrNotFound
	}

	return &item, nil
}

// Put inserts or updates an item in the cache.
func (c *cache) Put(ctx context.Context, item *Item) error {
	// Check context before writing.
	if err := ctx.Err(); err != nil {
		return err
	}

	data, err := json.Marshal(item)
	if err != nil {
		return err
	}

	itemPath := c.itemPath(item.Path)
	tmp, err := os.CreateTemp(c.dir, filepath.Base(itemPath)+".*.tmp")
	if err != nil {
		return err
	}

	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}

	if err == nil {
		err = os.Rename(tmp.Name(), itemPath)
	}

	if err != nil {
		_ = os.Remove(tmp.Name())
	}

	return err
}
