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
//nolint:typecheck
package build

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"

	buildconfig "github.com/modelpack/modctl/pkg/backend/build/config"
	"github.com/modelpack/modctl/pkg/backend/build/hooks"
	pkgcodec "github.com/modelpack/modctl/pkg/codec"
	buildmock "github.com/modelpack/modctl/test/mocks/backend/build"
	storagemock "github.com/modelpack/modctl/test/mocks/storage"
)

type BuilderTestSuite struct {
	suite.Suite
	mockStorage        *storagemock.Storage
	mockOutputStrategy *buildmock.OutputStrategy
	builder            *abstractBuilder
	tempDir            string
	tempFile           string
}

func (s *BuilderTestSuite) SetupTest() {
	s.mockStorage = new(storagemock.Storage)
	s.mockOutputStrategy = new(buildmock.OutputStrategy)

	s.builder = &abstractBuilder{
		store:    s.mockStorage,
		repo:     "test-repo",
		tag:      "test-tag",
		strategy: s.mockOutputStrategy,
	}

	// Create a temporary directory and file for testing.
	var err error
	s.tempDir, err = os.MkdirTemp("", "builder-test")
	s.Require().NoError(err)

	s.tempFile = filepath.Join(s.tempDir, "test-file.txt")
	err = os.WriteFile(s.tempFile, []byte("test content"), 0666)
	s.Require().NoError(err)
}

func (s *BuilderTestSuite) TearDownTest() {
	os.RemoveAll(s.tempDir)
}

func (s *BuilderTestSuite) TestNewBuilder() {
	testCases := []struct {
		name       string
		outputType OutputType
		expectErr  bool
	}{
		{
			name:       "local output",
			outputType: OutputTypeLocal,
			expectErr:  false,
		},
		{
			name:       "remote output",
			outputType: OutputTypeRemote,
			expectErr:  false,
		},
		{
			name:       "unsupported output type",
			outputType: "invalid",
			expectErr:  true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// We're not fully testing the output strategies here, just ensuring the right type is selected.
			builder, err := NewBuilder(tc.outputType, s.mockStorage, "localhost/test-repo", "test-tag")

			if tc.expectErr {
				s.Error(err)
				s.Nil(builder)
			} else {
				s.NoError(err)
				s.NotNil(builder)
			}
		})
	}
}

// recordingStrategy is a hand-written OutputStrategy used by TestBuildLayer.
//
// BuildLayer hands OutputLayer a live *io.PipeReader whose background tar
// writer goroutine is mid-write. The generated testify mock formats every
// argument with fmt (via mock.Arguments.Diff) when matching the call, which
// reflects into the pipe's internal state concurrently with that writer -- a
// data race reported under `go test -race`. This fake reads the reader like
// the real strategies do, which avoids the reflection and unblocks the writer
// goroutine.
type recordingStrategy struct {
	OutputStrategy // OutputConfig/OutputManifest are unused by this test.

	desc ocispec.Descriptor
	err  error

	called    bool
	mediaType string
	relPath   string
	destPath  string
	digest    string
	size      int64
	gotReader bool
	data      []byte
}

func (r *recordingStrategy) OutputLayer(
	_ context.Context,
	mediaType, relPath, destPath, digest string,
	size int64,
	reader io.Reader,
	_ hooks.Hooks,
) (ocispec.Descriptor, error) {
	r.called = true
	r.mediaType, r.relPath, r.destPath, r.digest, r.size = mediaType, relPath, destPath, digest, size
	r.gotReader = reader != nil
	if reader != nil {
		r.data, _ = io.ReadAll(reader)
	}
	return r.desc, r.err
}

func (s *BuilderTestSuite) TestBuildLayer() {
	s.Run("successful build layer", func() {
		expectedDesc := ocispec.Descriptor{
			MediaType: "test/media-type.tar",
			Digest:    "sha256:test",
			Size:      100,
		}

		// Use a hand-written strategy instead of the testify mock: BuildLayer
		// passes OutputLayer a live *io.PipeReader, and the mock's argument
		// diffing formats it with fmt, racing with the pipe's writer goroutine.
		strategy := &recordingStrategy{
			OutputStrategy: s.mockOutputStrategy,
			desc:           expectedDesc,
		}
		s.builder.strategy = strategy
		defer func() {
			s.builder.strategy = s.mockOutputStrategy
		}()

		desc, err := s.builder.BuildLayer(context.Background(), "test/media-type.tar", s.tempDir, s.tempFile, "", hooks.NewHooks())
		s.NoError(err)
		s.True(strategy.called)
		s.Equal("test/media-type.tar", strategy.mediaType)
		s.Equal("test-file.txt", strategy.relPath)
		s.Equal("", strategy.destPath)
		s.True(strategy.gotReader)
		s.Equal(expectedDesc.MediaType, desc.MediaType)
		s.Equal(expectedDesc.Digest, desc.Digest)
		s.Equal(expectedDesc.Size, desc.Size)
	})

	s.Run("tar layer stores the file under the destination path", func() {
		strategy := &recordingStrategy{OutputStrategy: s.mockOutputStrategy}
		s.builder.strategy = strategy
		defer func() {
			s.builder.strategy = s.mockOutputStrategy
		}()

		_, err := s.builder.BuildLayer(
			context.Background(),
			"test/media-type.tar",
			s.tempDir,
			s.tempFile,
			"docs/test-file.txt",
			hooks.NewHooks(),
		)
		s.Require().NoError(err)
		s.Equal("test-file.txt", strategy.relPath)
		s.Equal("docs/test-file.txt", strategy.destPath)

		// The extraction of a tar layer uses the tar header and ignores the
		// filepath annotation, so the header must contain the destination path.
		header, err := tar.NewReader(bytes.NewReader(strategy.data)).Next()
		s.Require().NoError(err)
		s.Equal("docs/test-file.txt", header.Name)

		// The digest is calculated on a first encoding and the output uses a
		// second one. Both must use the same path.
		s.Equal(fmt.Sprintf("sha256:%x", sha256.Sum256(strategy.data)), strategy.digest)
	})

	s.Run("file not found", func() {
		_, err := s.builder.BuildLayer(context.Background(), "test/media-type.tar", s.tempDir, filepath.Join(s.tempDir, "non-existent.txt"), "", hooks.NewHooks())
		s.Error(err)
	})

	s.Run("directory not supported", func() {
		_, err := s.builder.BuildLayer(context.Background(), "test/media-type.tar", s.tempDir, s.tempDir, "", hooks.NewHooks())
		s.Error(err)
		s.True(strings.Contains(err.Error(), "is a directory and not supported yet"))
	})
}

func (s *BuilderTestSuite) TestBuildConfig() {
	s.Run("successful build config", func() {
		expectedDesc := ocispec.Descriptor{
			MediaType: modelspec.MediaTypeModelConfig,
			Digest:    "sha256:test",
			Size:      100,
		}

		modelConfig := &buildconfig.Model{
			Architecture: "transformer",
			Format:       "safetensors",
			Precision:    "fp16",
			Quantization: "q4_0",
			ParamSize:    "7B",
			Family:       "llama",
			Name:         "llama-2",
		}

		config, err := BuildModelConfig(modelConfig, []ocispec.Descriptor{})
		s.NoError(err)

		s.mockOutputStrategy.On("OutputConfig", mock.Anything, modelspec.MediaTypeModelConfig, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(expectedDesc, nil).Once()

		desc, err := s.builder.BuildConfig(context.Background(), config, hooks.NewHooks())
		s.NoError(err)
		s.Equal(expectedDesc, desc)

		s.mockOutputStrategy.AssertExpectations(s.T())
	})

	s.Run("output strategy error", func() {
		modelConfig := &buildconfig.Model{
			Architecture: "transformer",
			Format:       "safetensors",
			Precision:    "fp16",
			Quantization: "q4_0",
			ParamSize:    "7B",
			Family:       "llama",
			Name:         "llama-2",
		}

		config, err := BuildModelConfig(modelConfig, []ocispec.Descriptor{})
		s.NoError(err)

		s.mockOutputStrategy.On("OutputConfig", mock.Anything, modelspec.MediaTypeModelConfig, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(ocispec.Descriptor{}, errors.New("output error")).Once()

		_, err = s.builder.BuildConfig(context.Background(), config, hooks.NewHooks())
		s.Error(err)
		s.True(strings.Contains(err.Error(), "output error"))
	})
}

func (s *BuilderTestSuite) TestBuildManifest() {
	s.Run("successful build manifest", func() {
		layers := []ocispec.Descriptor{
			{
				MediaType: "test/layer",
				Digest:    "sha256:layer1",
				Size:      100,
			},
		}
		config := ocispec.Descriptor{
			MediaType: modelspec.MediaTypeModelConfig,
			Digest:    "sha256:config",
			Size:      50,
		}
		annotations := map[string]string{"test": "value"}

		expectedDesc := ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageManifest,
			Digest:    "sha256:manifest",
			Size:      200,
		}

		s.mockOutputStrategy.On("OutputManifest", mock.Anything, ocispec.MediaTypeImageManifest, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(expectedDesc, nil).Once()

		desc, err := s.builder.BuildManifest(context.Background(), layers, config, annotations, hooks.NewHooks())
		s.NoError(err)
		s.Equal(expectedDesc, desc)
	})

	s.Run("output strategy error", func() {
		layers := []ocispec.Descriptor{{}}
		config := ocispec.Descriptor{}
		annotations := map[string]string{}

		s.mockOutputStrategy.On("OutputManifest", mock.Anything, ocispec.MediaTypeImageManifest, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(ocispec.Descriptor{}, errors.New("manifest error")).Once()

		_, err := s.builder.BuildManifest(context.Background(), layers, config, annotations, hooks.NewHooks())
		s.Error(err)
		s.True(strings.Contains(err.Error(), "manifest error"))
	})
}

func (s *BuilderTestSuite) TestBuildModelConfig() {
	modelConfig := &buildconfig.Model{
		Architecture: "transformer",
		Format:       "gguf",
		Precision:    "fp16",
		Quantization: "q4_0",
		ParamSize:    "7B",
		Family:       "llama",
		Name:         "llama-2",
	}

	model, err := BuildModelConfig(modelConfig, []ocispec.Descriptor{
		{Digest: godigest.Digest("sha256:layer-1")},
		{Digest: godigest.Digest("sha256:layer-2")},
	})
	s.NoError(err)
	s.NotNil(model)

	s.Equal("transformer", model.Config.Architecture)
	s.Equal("gguf", model.Config.Format)
	s.Equal("fp16", model.Config.Precision)
	s.Equal("q4_0", model.Config.Quantization)
	s.Equal("7B", model.Config.ParamSize)

	s.Equal("llama", model.Descriptor.Family)
	s.Equal("llama-2", model.Descriptor.Name)
	s.NotNil(model.Descriptor.CreatedAt)
	s.WithinDuration(time.Now(), *model.Descriptor.CreatedAt, 5*time.Second)

	s.Equal("layers", model.ModelFS.Type)
	s.Len(model.ModelFS.DiffIDs, 2)
	s.Equal("sha256:layer-1", model.ModelFS.DiffIDs[0].String())
	s.Equal("sha256:layer-2", model.ModelFS.DiffIDs[1].String())
}

func (s *BuilderTestSuite) TestComputeDigestAndSize_CallsOnHash() {
	content := "test content for hashing"
	filePath := filepath.Join(s.tempDir, "hash-test.txt")
	err := os.WriteFile(filePath, []byte(content), 0666)
	s.Require().NoError(err)

	info, err := os.Stat(filePath)
	s.Require().NoError(err)

	// Raw codec produces a seekable reader (os.File).
	codec, err := pkgcodec.New(pkgcodec.Raw)
	s.Require().NoError(err)

	var hashCalled bool
	var hashSize int64
	onHash := func(size int64, r io.Reader) io.Reader {
		hashCalled = true
		hashSize = size
		return r
	}

	reader, err := codec.Encode(filePath, s.tempDir, "")
	s.Require().NoError(err)

	_, digest, size, err := s.builder.computeDigestAndSize(
		context.Background(),
		"test/media-type.raw",
		filePath,
		s.tempDir,
		"",
		info,
		reader,
		codec,
		onHash,
	)

	s.NoError(err)
	s.True(hashCalled, "onHash callback should be called")
	s.Equal(info.Size(), hashSize)
	s.NotEmpty(digest)
	s.Equal(int64(len(content)), size)
}

func (s *BuilderTestSuite) TestComputeDigestAndSize_OnHashWrapsReader() {
	content := "wrap test content"
	filePath := filepath.Join(s.tempDir, "wrap-test.txt")
	err := os.WriteFile(filePath, []byte(content), 0666)
	s.Require().NoError(err)

	info, err := os.Stat(filePath)
	s.Require().NoError(err)

	codec, err := pkgcodec.New(pkgcodec.Raw)
	s.Require().NoError(err)

	// onHash wraps the reader with a counting wrapper.
	var bytesRead int64
	onHash := func(size int64, r io.Reader) io.Reader {
		return &countingReader{reader: r, count: &bytesRead}
	}

	reader, err := codec.Encode(filePath, s.tempDir, "")
	s.Require().NoError(err)

	_, digest, size, err := s.builder.computeDigestAndSize(
		context.Background(),
		"test/media-type.raw",
		filePath,
		s.tempDir,
		"",
		info,
		reader,
		codec,
		onHash,
	)

	s.NoError(err)
	s.NotEmpty(digest)
	s.Equal(int64(len(content)), size)
	s.Equal(int64(len(content)), bytesRead, "wrapped reader should have been fully read")
}

func (s *BuilderTestSuite) TestComputeDigestAndSize_ReaderFails() {
	filePath := filepath.Join(s.tempDir, "fail-test.txt")
	err := os.WriteFile(filePath, []byte("data"), 0666)
	s.Require().NoError(err)

	info, err := os.Stat(filePath)
	s.Require().NoError(err)

	codec, err := pkgcodec.New(pkgcodec.Raw)
	s.Require().NoError(err)

	onHash := func(size int64, r io.Reader) io.Reader { return r }

	// Use a reader that fails mid-read.
	failReader := &failingReader{err: errors.New("read error")}

	_, _, _, err = s.builder.computeDigestAndSize(
		context.Background(),
		"test/media-type.raw",
		filePath,
		s.tempDir,
		"",
		info,
		failReader,
		codec,
		onHash,
	)
	s.Error(err)
	s.Contains(err.Error(), "read error")
}

// countingReader wraps a reader and counts bytes read.
type countingReader struct {
	reader io.Reader
	count  *int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	*r.count += int64(n)
	return n, err
}

// failingReader always returns an error.
type failingReader struct {
	err error
}

func (r *failingReader) Read(p []byte) (int, error) {
	return 0, r.err
}

func (s *BuilderTestSuite) TestBuildLayer_OnErrorOnHashFailure() {
	// OnHash injects a failing reader so digest computation fails;
	// BuildLayer must then invoke OnError so the hashing bar is aborted.
	var onErrorCalled bool
	var onErrorName string
	h := hooks.NewHooks(
		hooks.WithOnHash(func(name string, size int64, reader io.Reader) io.Reader {
			return &failingReader{err: errors.New("hash read error")}
		}),
		hooks.WithOnError(func(name string, err error) {
			onErrorCalled = true
			onErrorName = name
		}),
	)

	_, err := s.builder.BuildLayer(context.Background(), "test/media-type.raw", s.tempDir, s.tempFile, "", h)

	s.Error(err)
	s.Contains(err.Error(), "hash read error")
	s.True(onErrorCalled, "OnError hook should be called on hash failure")
	s.Equal("test-file.txt", onErrorName)
}

func TestBuilderSuite(t *testing.T) {
	suite.Run(t, new(BuilderTestSuite))
}

func createTempFile(t *testing.T, dir, pattern, content string) string {
	t.Helper()
	f, err := os.CreateTemp(dir, pattern)
	assert.NoError(t, err)
	_, err = f.WriteString(content)
	assert.NoError(t, err)
	err = f.Close()
	assert.NoError(t, err)
	return f.Name()
}

func createTempDir(t *testing.T, dir, pattern string) string {
	t.Helper()
	name, err := os.MkdirTemp(dir, pattern)
	assert.NoError(t, err)
	return name
}

func TestGetFileMetadata(t *testing.T) {
	baseTempDir := t.TempDir()

	// --- Test Case 1: Regular File ---
	t.Run("Regular File", func(t *testing.T) {
		content := "hello world"
		filePath := createTempFile(t, baseTempDir, "testfile-*.txt", content)
		fileInfo, err := os.Stat(filePath) // Get ground truth info
		assert.NoError(t, err)

		metadata, err := getFileMetadata(filePath)
		assert.NoError(t, err)

		assert.Equal(t, filepath.Base(filePath), metadata.Name)
		assert.Equal(t, int64(len(content)), metadata.Size)
		assert.Equal(t, uint32(fileInfo.Mode().Perm()), metadata.Mode)
		assert.Equal(t, byte(0), metadata.Typeflag, "Typeflag should be 0 for regular file")
		assert.WithinDuration(t, fileInfo.ModTime(), metadata.ModTime, time.Second)

		// Check UID/GID only on Unix-like systems
		if stat, ok := fileInfo.Sys().(*syscall.Stat_t); ok {
			assert.Equal(t, stat.Uid, metadata.Uid, "UID mismatch")
			assert.Equal(t, stat.Gid, metadata.Gid, "GID mismatch")
		} else if runtime.GOOS != "windows" {
			// If not windows and not syscall.Stat_t, something is unexpected
			t.Logf("Warning: Could not get syscall.Stat_t on non-Windows OS (%s)", runtime.GOOS)
		} else {
			// On Windows, expect 0 as syscall.Stat_t assertion fails
			assert.Equal(t, uint32(0), metadata.Uid, "UID should be 0 on Windows")
			assert.Equal(t, uint32(0), metadata.Gid, "GID should be 0 on Windows")
		}
	})

	// --- Test Case 2: Directory ---
	t.Run("Directory", func(t *testing.T) {
		dirPath := createTempDir(t, baseTempDir, "testdir-*")
		dirInfo, err := os.Stat(dirPath)
		assert.NoError(t, err)

		metadata, err := getFileMetadata(dirPath)
		assert.NoError(t, err)

		assert.Equal(t, filepath.Base(dirPath), metadata.Name)
		assert.Equal(t, dirInfo.Size(), metadata.Size)
		assert.Equal(t, uint32(dirInfo.Mode().Perm()), metadata.Mode)
		assert.Equal(t, byte(5), metadata.Typeflag, "Typeflag should be 5 for directory")
		assert.WithinDuration(t, dirInfo.ModTime(), metadata.ModTime, time.Second)

		// Check UID/GID only on Unix-like systems
		if stat, ok := dirInfo.Sys().(*syscall.Stat_t); ok {
			assert.Equal(t, stat.Uid, metadata.Uid, "UID mismatch")
			assert.Equal(t, stat.Gid, metadata.Gid, "GID mismatch")
		} else if runtime.GOOS != "windows" {
			t.Logf("Warning: Could not get syscall.Stat_t on non-Windows OS (%s)", runtime.GOOS)
		} else {
			assert.Equal(t, uint32(0), metadata.Uid, "UID should be 0 on Windows")
			assert.Equal(t, uint32(0), metadata.Gid, "GID should be 0 on Windows")
		}
	})
}
