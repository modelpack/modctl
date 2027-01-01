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

package build

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/modelpack/modctl/pkg/archiver"
	"github.com/modelpack/modctl/pkg/backend/build/hooks"
	pkgcodec "github.com/modelpack/modctl/pkg/codec"
	"github.com/modelpack/modctl/test/helpers"
)

const (
	// tarWriterFunc is the name of the goroutine that writes the archive for
	// the tar codec.
	tarWriterFunc = "archiver.Tar.func1"

	// tarMediaType and rawMediaType select the tar codec and the raw codec.
	tarMediaType = "test/media-type.tar"
	rawMediaType = "test/media-type.raw"
)

// countGoroutines returns the number of goroutines that have name in their
// stack.
func countGoroutines(name string) int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Count(string(buf[:n]), name)
		}

		buf = make([]byte, 2*len(buf))
	}
}

// countOpenFiles returns the number of file descriptors of this process that
// point to a file below dir. It returns 0 if the platform does not have
// /proc/self/fd.
func countOpenFiles(dir string) int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0
	}

	count := 0
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err == nil && strings.HasPrefix(target, dir+string(filepath.Separator)) {
			count++
		}
	}

	return count
}

// requireReadersClosed fails the test if a goroutine of the tar codec stays
// alive or a file below dir stays open.
func requireReadersClosed(t *testing.T, dir string, goroutinesBefore int) {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for {
		goroutines := countGoroutines(tarWriterFunc) - goroutinesBefore
		files := countOpenFiles(dir)
		if goroutines <= 0 && files == 0 {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf(
				"%d goroutines of the tar codec are alive and %d source files are open",
				goroutines, files,
			)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// newLayerFile writes a file of 1 MiB in a new work directory, and returns the
// work directory and the file path.
func newLayerFile(t *testing.T) (string, string) {
	t.Helper()

	workDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(workDir, "model.bin")
	if err := os.WriteFile(path, make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}

	return workDir, path
}

// partialReadStrategy is an OutputStrategy that does not read the layer
// reader to the end. A failed upload and a layer that is already in the
// destination have this effect.
type partialReadStrategy struct {
	OutputStrategy // OutputConfig/OutputManifest are unused by these tests.

	// readBytes is the number of bytes to read before OutputLayer returns.
	readBytes int64
	// err is the error that OutputLayer returns.
	err error
}

func (s *partialReadStrategy) OutputLayer(
	_ context.Context,
	mediaType, _, _, digest string,
	size int64,
	reader io.Reader,
	_ hooks.Hooks,
) (ocispec.Descriptor, error) {
	if _, err := io.CopyN(io.Discard, reader, s.readBytes); err != nil {
		return ocispec.Descriptor{}, err
	}

	return ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    godigest.Digest(digest),
		Size:      size,
	}, s.err
}

// TestBuildLayer_ClosesReader makes sure that BuildLayer closes the encoded
// reader when the digest calculation fails, and when the output strategy does
// not read the reader to the end.
func TestBuildLayer_ClosesReader(t *testing.T) {
	const rounds = 10

	// A file that is not closed stays open until the garbage collector runs.
	// Stop the garbage collector, so that the test result does not depend on it.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	errHash := errors.New("hash failed")
	errOutput := errors.New("upload failed")

	tests := []struct {
		name string
		// hashErr is the error of the digest calculation, if any.
		hashErr error
		// strategy is the output strategy. Its error is the error of the output.
		strategy *partialReadStrategy
	}{
		{
			name:     "digest calculation fails",
			hashErr:  errHash,
			strategy: &partialReadStrategy{},
		},
		{
			name:     "output fails",
			strategy: &partialReadStrategy{readBytes: 16, err: errOutput},
		},
		{
			name:     "output does not read",
			strategy: &partialReadStrategy{},
		},
	}

	for _, mediaType := range []string{tarMediaType, rawMediaType} {
		for _, tt := range tests {
			name := pkgcodec.TypeFromMediaType(mediaType) + " layer, " + tt.name
			t.Run(name, func(t *testing.T) {
				workDir, path := newLayerFile(t)
				builder := &abstractBuilder{strategy: tt.strategy}
				goroutinesBefore := countGoroutines(tarWriterFunc)

				wantErr := tt.strategy.err
				h := hooks.NewHooks()
				if tt.hashErr != nil {
					wantErr = tt.hashErr
					h = hooks.NewHooks(
						hooks.WithOnHash(func(_ string, _ int64, _ io.Reader) io.Reader {
							return &failingReader{err: tt.hashErr}
						}),
					)
				}

				for range rounds {
					_, err := builder.BuildLayer(
						context.Background(), mediaType, workDir, path, "", h,
					)
					if !errors.Is(err, wantErr) {
						t.Fatalf("BuildLayer error = %v, want %v", err, wantErr)
					}
				}

				requireReadersClosed(t, workDir, goroutinesBefore)
			})
		}
	}
}

// wrappedReader hides the type of the reader, as the reader of a progress bar
// does.
type wrappedReader struct {
	io.Reader
}

// TestBuildLayer_RemoteLayerExists_ClosesReader makes sure that a tar layer
// that is already in the remote registry does not leave the goroutine of the
// tar codec blocked, also when a hook wraps the reader.
func TestBuildLayer_RemoteLayerExists_ClosesReader(t *testing.T) {
	const rounds = 10

	tests := []struct {
		name    string
		onStart hooks.OnStartFunc
	}{
		{
			name: "hook returns the reader",
			onStart: func(_ string, _ int64, reader io.Reader) io.Reader {
				return reader
			},
		},
		{
			name: "hook wraps the reader",
			onStart: func(_ string, _ int64, reader io.Reader) io.Reader {
				return &wrappedReader{Reader: reader}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workDir, path := newLayerFile(t)

			// Put the encoded layer in the remote registry.
			encoded, err := archiver.Tar(path, workDir, "")
			if err != nil {
				t.Fatal(err)
			}
			defer encoded.Close()

			content, err := io.ReadAll(encoded)
			if err != nil {
				t.Fatal(err)
			}

			registry := helpers.NewMockRegistry()
			defer registry.Close()
			registry.AddBlobWithDigest(fmt.Sprintf("sha256:%x", sha256.Sum256(content)), content)

			repo := registry.Host() + "/test/model"
			strategy, err := NewRemoteOutput(&config{plainHTTP: true}, repo, "v1")
			if err != nil {
				t.Fatal(err)
			}

			builder := &abstractBuilder{strategy: strategy}
			goroutinesBefore := countGoroutines(tarWriterFunc)

			for range rounds {
				desc, err := builder.BuildLayer(
					context.Background(), tarMediaType, workDir, path, "",
					hooks.NewHooks(hooks.WithOnStart(tt.onStart)),
				)
				if err != nil {
					t.Fatalf("BuildLayer error: %v", err)
				}

				if desc.Size != int64(len(content)) {
					t.Fatalf("layer size = %d, want %d", desc.Size, len(content))
				}
			}

			requireReadersClosed(t, workDir, goroutinesBefore)
		})
	}
}
