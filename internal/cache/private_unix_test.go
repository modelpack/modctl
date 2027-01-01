//go:build unix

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
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
