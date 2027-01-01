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

package modelfile

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmodelfile "github.com/modelpack/modctl/pkg/config/modelfile"
)

const (
	linkTestConfig = "config.json"
	linkTestModel  = "uncond/model.ckpt"
)

// writeWorkspaceFile creates a file of the given size in the workspace. The
// file has no data blocks, so a large size uses no disk space.
func writeWorkspaceFile(t *testing.T, workspace, relPath string, size int64) {
	t.Helper()

	path := filepath.Join(workspace, relPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	require.NoError(t, os.Truncate(path, size))
}

// linkInWorkspace creates the symbolic link relPath in the workspace. It
// skips the test if the platform does not let the test create a link.
func linkInWorkspace(t *testing.T, workspace, target, relPath string) {
	t.Helper()

	if err := os.Symlink(target, filepath.Join(workspace, relPath)); err != nil {
		t.Skipf("cannot create a symbolic link: %v", err)
	}
}

// generateForLinks generates the modelfile of the workspace.
func generateForLinks(t *testing.T, workspace string, exclude ...string) Modelfile {
	t.Helper()

	mf, err := NewModelfileByWorkspace(workspace, &configmodelfile.GenerateConfig{
		Name:            "link-test",
		ExcludePatterns: exclude,
	})
	require.NoError(t, err)

	return mf
}

func TestGenerate_LinkToDirectory_ListsFilesBelowLink(t *testing.T) {
	workspace := t.TempDir()
	writeWorkspaceFile(t, workspace, linkTestConfig, 16)
	writeWorkspaceFile(t, workspace, linkTestModel, 16)
	linkInWorkspace(t, workspace, "uncond", "cond")

	mf := generateForLinks(t, workspace)

	assert.ElementsMatch(t, []string{"cond/model.ckpt", linkTestModel}, mf.GetModels())
	assert.Empty(t, mf.GetCodes(), "the link must not be listed as a file")
}

func TestGenerate_LinkToFile_UsesSizeOfTarget(t *testing.T) {
	workspace := t.TempDir()
	// The names have no known extension, so only the size selects the type.
	writeWorkspaceFile(t, workspace, "weights", WeightFileSizeThreshold+1)
	linkInWorkspace(t, workspace, "weights", "weights_link")

	mf := generateForLinks(t, workspace)

	assert.ElementsMatch(t, []string{"weights", "weights_link"}, mf.GetModels())
	assert.Empty(t, mf.GetCodes())
}

func TestGenerate_LinkWithoutTarget_IsSkipped(t *testing.T) {
	workspace := t.TempDir()
	writeWorkspaceFile(t, workspace, linkTestModel, 16)
	linkInWorkspace(t, workspace, "missing-target", "broken.bin")

	mf := generateForLinks(t, workspace)

	assert.Equal(t, []string{linkTestModel}, mf.GetModels())
}

func TestGenerate_LinkToContainingDirectory_IsSkipped(t *testing.T) {
	t.Run("link to the same directory and to the workspace", func(t *testing.T) {
		workspace := t.TempDir()
		writeWorkspaceFile(t, workspace, "sub/model.bin", 16)
		linkInWorkspace(t, workspace, ".", "sub/self")
		linkInWorkspace(t, workspace, "..", "sub/workspace")

		mf := generateForLinks(t, workspace)

		assert.Equal(t, []string{"sub/model.bin"}, mf.GetModels())
		assert.Empty(t, mf.GetCodes(), "the links must not be listed as files")
	})

	t.Run("2 directories with a link to each other", func(t *testing.T) {
		workspace := t.TempDir()
		writeWorkspaceFile(t, workspace, "a/one.bin", 16)
		writeWorkspaceFile(t, workspace, "b/two.bin", 16)
		linkInWorkspace(t, workspace, "../b", "a/to_b")
		linkInWorkspace(t, workspace, "../a", "b/to_a")

		mf := generateForLinks(t, workspace)

		assert.ElementsMatch(t, []string{
			"a/one.bin",
			"a/to_b/two.bin",
			"b/two.bin",
			"b/to_a/one.bin",
		}, mf.GetModels())
	})
}

func TestGenerate_ExcludePattern_AppliesToLinkedDirectory(t *testing.T) {
	workspace := t.TempDir()
	writeWorkspaceFile(t, workspace, linkTestModel, 16)
	linkInWorkspace(t, workspace, "uncond", "cond")

	mf := generateForLinks(t, workspace, "cond")

	assert.Equal(t, []string{linkTestModel}, mf.GetModels())
}

func TestGenerate_TooManyLinksToDirectories_ReturnsError(t *testing.T) {
	workspace := t.TempDir()
	writeWorkspaceFile(t, workspace, linkTestModel, 16)
	require.NoError(t, os.Mkdir(filepath.Join(workspace, "empty"), 0o755))
	for i := 0; i <= maxFollowedDirLinks; i++ {
		linkInWorkspace(t, workspace, "empty", fmt.Sprintf("link-%04d", i))
	}

	_, err := NewModelfileByWorkspace(workspace, &configmodelfile.GenerateConfig{Name: "link-test"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "symbolic links to directories")
}
