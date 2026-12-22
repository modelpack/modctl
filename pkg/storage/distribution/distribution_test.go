/*
 *     Copyright 2026 The ModelPack Authors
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

package distribution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	distribution "github.com/distribution/distribution/v3"
	godigest "github.com/opencontainers/go-digest"
	spec "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestPushBlobPropagatesCommitError(t *testing.T) {
	storage, err := NewStorage(t.TempDir())
	require.NoError(t, err)

	_, _, err = storage.PushBlob(context.Background(), "example.com/test", bytes.NewBufferString("blob"), ocispec.Descriptor{
		Digest: godigest.FromString("different blob"),
		Size:   4,
	})

	var invalidDigest distribution.ErrBlobInvalidDigest
	require.True(t, errors.As(err, &invalidDigest))
}

func TestListRepositoriesOnFreshStorage(t *testing.T) {
	rootDir := t.TempDir()
	storage, err := NewStorage(rootDir)
	require.NoError(t, err)

	repos, err := storage.ListRepositories(context.Background())
	require.NoError(t, err)
	require.Empty(t, repos)

	requireEmptyDir(t, rootDir)
}

func TestPerformGCOnFreshStorage(t *testing.T) {
	rootDir := t.TempDir()
	storage, err := NewStorage(rootDir)
	require.NoError(t, err)

	require.NoError(t, storage.PerformGC(context.Background(), false, true))

	requireEmptyDir(t, rootDir)
}

func TestPerformPurgeUploadsOnFreshStorage(t *testing.T) {
	rootDir := t.TempDir()
	storage, err := NewStorage(rootDir)
	require.NoError(t, err)

	require.NoError(t, storage.PerformPurgeUploads(context.Background(), false))

	requireEmptyDir(t, rootDir)
}

func TestPerformGCWithoutBlobsRoot(t *testing.T) {
	storage, err := NewStorage(t.TempDir())
	require.NoError(t, err)

	// a failed first push leaves the upload in the repositories root,
	// while the blobs root is still missing.
	ctx := context.Background()
	desc := ocispec.Descriptor{Digest: godigest.FromString("different blob"), Size: 4}
	_, _, err = storage.PushBlob(ctx, "example.com/test", bytes.NewBufferString("blob"), desc)
	require.Error(t, err)

	exists, err := storage.exists(ctx, repositoriesRootPath)
	require.NoError(t, err)
	require.True(t, exists)

	exists, err = storage.exists(ctx, blobsRootPath)
	require.NoError(t, err)
	require.False(t, exists)

	require.NoError(t, storage.PerformGC(ctx, false, true))
	require.NoError(t, storage.PerformPurgeUploads(ctx, false))
}

func TestListAndPruneOnPopulatedStorage(t *testing.T) {
	storage, err := NewStorage(t.TempDir())
	require.NoError(t, err)

	ctx := context.Background()
	repo := "example.com/test"
	config := bytes.NewBufferString("{}")
	configDigest, configSize, err := storage.PushBlob(ctx, repo, config, ocispec.Descriptor{})
	require.NoError(t, err)

	unused := bytes.NewBufferString("unused blob")
	unusedDigest, _, err := storage.PushBlob(ctx, repo, unused, ocispec.Descriptor{})
	require.NoError(t, err)

	manifest, err := json.Marshal(ocispec.Manifest{
		Versioned: spec.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config: ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageConfig,
			Digest:    godigest.Digest(configDigest),
			Size:      configSize,
		},
		Layers: []ocispec.Descriptor{},
	})
	require.NoError(t, err)

	_, err = storage.PushManifest(ctx, repo, "v1", manifest)
	require.NoError(t, err)

	// the layout roots must match the paths which distribution writes to,
	// otherwise the populated storage will be treated as a fresh one.
	exists, err := storage.exists(ctx, repositoriesRootPath, blobsRootPath)
	require.NoError(t, err)
	require.True(t, exists)

	repos, err := storage.ListRepositories(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{repo}, repos)

	require.NoError(t, storage.PerformGC(ctx, false, true))
	require.NoError(t, storage.PerformPurgeUploads(ctx, false))

	// the gc must keep the referenced blob and remove the unused one.
	exists, err = storage.StatBlob(ctx, repo, configDigest)
	require.NoError(t, err)
	require.True(t, exists)

	exists, err = storage.StatBlob(ctx, repo, unusedDigest)
	require.NoError(t, err)
	require.False(t, exists)
}

// requireEmptyDir requires the directory to have no entries.
func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
