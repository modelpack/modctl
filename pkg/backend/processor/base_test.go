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

package processor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	buildmock "github.com/modelpack/modctl/test/mocks/backend/build"
	"github.com/modelpack/modctl/test/mocks/storage"
)

// TestProcess_Directory_ReturnsErrorBeforeBuild makes sure that a Modelfile
// entry that is a directory fails before the first attempt to build a layer.
// The retry of a failed attempt waits 5 seconds or more.
func TestProcess_Directory_ReturnsErrorBeforeBuild(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		link    bool
	}{
		{name: "directory", pattern: "weights"},
		{name: "directory that a pattern matches", pattern: "weight*"},
		{name: "symbolic link to a directory", pattern: "link", link: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workDir := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(workDir, "weights"), 0o755))
			if tt.link {
				if err := os.Symlink("weights", filepath.Join(workDir, "link")); err != nil {
					t.Skipf("cannot create a symbolic link: %v", err)
				}
			}

			anyArgs := []any{
				mock.Anything, mock.Anything, mock.Anything,
				mock.Anything, mock.Anything, mock.Anything,
			}
			builder := &buildmock.Builder{}
			builder.On("BuildLayer", anyArgs...).
				Return(ocispec.Descriptor{}, errors.New("is a directory and not supported yet"))

			proc := NewModelProcessor(
				&storage.Storage{}, modelspec.MediaTypeModelWeight, []string{tt.pattern}, "",
			)

			start := time.Now()
			_, err := proc.Process(context.Background(), builder, workDir)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "is a directory and not supported yet")
			assert.Less(t, time.Since(start), 2*time.Second)
			builder.AssertNotCalled(t, "BuildLayer")
		})
	}
}
