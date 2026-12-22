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
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/modelpack/modctl/pkg/config"
	"github.com/modelpack/modctl/test/helpers"
	storageMock "github.com/modelpack/modctl/test/mocks/storage"
)

// concurrencyTestDeadline is the time limit for one operation. An operation
// in these tests completes in less than 1 second.
const concurrencyTestDeadline = 10 * time.Second

// unvalidatedConcurrency lists the values that the command line rejects. A
// library caller can pass them, because it does not call Validate. The value 0
// is the zero value of a configuration that the caller builds by hand.
var unvalidatedConcurrency = []int{0, -1}

// requireReturn runs fn and stops the test if fn does not return in time.
func requireReturn(t *testing.T, fn func() error) error {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- fn() }()

	select {
	case err := <-done:
		return err
	case <-time.After(concurrencyTestDeadline):
		t.Fatalf("the operation did not return in %s", concurrencyTestDeadline)
		return nil
	}
}

func TestConcurrencyLimit(t *testing.T) {
	tests := []struct {
		configured int
		fallback   int
		want       int
	}{
		{configured: -1, fallback: 5, want: -1},
		{configured: 0, fallback: 5, want: 5},
		{configured: 1, fallback: 5, want: 1},
		{configured: 8, fallback: 5, want: 8},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("configured %d", tt.configured), func(t *testing.T) {
			assert.Equal(t, tt.want, concurrencyLimit(tt.configured, tt.fallback))
		})
	}
}

func TestPull_UnvalidatedConcurrency_Returns(t *testing.T) {
	for _, concurrency := range unvalidatedConcurrency {
		t.Run(fmt.Sprintf("concurrency %d", concurrency), func(t *testing.T) {
			f := newPullTestFixture(t, 2)
			defer f.mr.Close()

			f.cfg.Concurrency = concurrency
			err := requireReturn(t, func() error {
				return f.backend.Pull(context.Background(), f.target, f.cfg)
			})
			require.NoError(t, err)

			// The storage receives 2 layers and 1 config, then the manifest.
			f.store.AssertNumberOfCalls(t, "PushBlob", 3)
			f.store.AssertNumberOfCalls(t, "PushManifest", 1)
		})
	}
}

func TestPush_UnvalidatedConcurrency_Returns(t *testing.T) {
	for _, concurrency := range unvalidatedConcurrency {
		t.Run(fmt.Sprintf("concurrency %d", concurrency), func(t *testing.T) {
			f := newPushTestFixture(t)
			defer f.mr.Close()

			f.cfg.Concurrency = concurrency
			err := requireReturn(t, func() error {
				return f.backend.Push(context.Background(), f.target, f.cfg)
			})
			require.NoError(t, err)
			hasLayer := f.mr.BlobExists(f.blobDigest.String())
			assert.True(t, hasLayer, "the layer is not in the registry")
		})
	}
}

func TestFetch_UnvalidatedConcurrency_Returns(t *testing.T) {
	for _, concurrency := range unvalidatedConcurrency {
		t.Run(fmt.Sprintf("concurrency %d", concurrency), func(t *testing.T) {
			mr := helpers.NewMockRegistry()
			defer mr.Close()

			files := map[string]string{"a.txt": "content of a", "b.txt": "content of b"}
			manifest := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest}
			for name, content := range files {
				manifest.Layers = append(manifest.Layers, ocispec.Descriptor{
					MediaType:   modelspec.MediaTypeModelDocRaw,
					Digest:      godigest.Digest(mr.AddBlob([]byte(content))),
					Size:        int64(len(content)),
					Annotations: map[string]string{modelspec.AnnotationFilepath: name},
				})
			}
			mr.AddManifest("test/model:latest", manifest)

			cfg := config.NewFetch()
			cfg.PlainHTTP = true
			cfg.Output = t.TempDir()
			cfg.Patterns = []string{"*"}
			cfg.Concurrency = concurrency

			b := &backend{}
			err := requireReturn(t, func() error {
				return b.Fetch(context.Background(), mr.Host()+"/test/model:latest", cfg)
			})
			require.NoError(t, err)

			for name, content := range files {
				got, err := os.ReadFile(filepath.Join(cfg.Output, name))
				require.NoError(t, err)
				assert.Equal(t, content, string(got))
			}
		})
	}
}

func TestExtract_UnvalidatedConcurrency_Returns(t *testing.T) {
	for _, concurrency := range unvalidatedConcurrency {
		t.Run(fmt.Sprintf("concurrency %d", concurrency), func(t *testing.T) {
			const repo = "test/model"

			files := map[string]string{"a.txt": "content of a", "b.txt": "content of b"}
			store := storageMock.NewStorage(t)
			manifest := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest}
			for name, content := range files {
				digest := godigest.FromString(content)
				manifest.Layers = append(manifest.Layers, ocispec.Descriptor{
					MediaType:   modelspec.MediaTypeModelDocRaw,
					Digest:      digest,
					Size:        int64(len(content)),
					Annotations: map[string]string{modelspec.AnnotationFilepath: name},
				})
				// Maybe lets the test report the time limit, not an
				// expectation that the blocked operation did not meet.
				store.On("PullBlob", mock.Anything, repo, digest.String()).
					Maybe().
					Return(io.NopCloser(bytes.NewReader([]byte(content))), nil)
			}

			cfg := config.NewExtract()
			cfg.Output = t.TempDir()
			cfg.Concurrency = concurrency

			err := requireReturn(t, func() error {
				return exportModelArtifact(context.Background(), store, manifest, repo, cfg)
			})
			require.NoError(t, err)

			for name, content := range files {
				got, err := os.ReadFile(filepath.Join(cfg.Output, name))
				require.NoError(t, err)
				assert.Equal(t, content, string(got))
			}
		})
	}
}
