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
	"testing"

	legacymodelspec "github.com/dragonflyoss/model-spec/specs-go/v1"
	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/modelpack/modctl/pkg/config"
	"github.com/modelpack/modctl/test/helpers"
)

// The file paths and the pattern that the tests use more than once.
const (
	testConfigPath  = "config.json"
	testWeightPath  = "model.safetensors"
	testGuidePath   = "docs/guide.md"
	testJSONPattern = "*.json"
)

// layerWithPath returns a layer descriptor with the file path annotation.
func layerWithPath(annotation, path string) ocispec.Descriptor {
	return ocispec.Descriptor{
		MediaType:   modelspec.MediaTypeModelDocRaw,
		Digest:      godigest.FromString(path),
		Size:        int64(len(path)),
		Annotations: map[string]string{annotation: path},
	}
}

// layerPaths returns the file path of each layer.
func layerPaths(layers []ocispec.Descriptor) []string {
	paths := []string{}
	for _, layer := range layers {
		path := layer.Annotations[modelspec.AnnotationFilepath]
		if path == "" {
			path = layer.Annotations[legacymodelspec.AnnotationFilepath]
		}
		paths = append(paths, path)
	}

	return paths
}

func TestMatchLayers(t *testing.T) {
	layers := []ocispec.Descriptor{
		layerWithPath(modelspec.AnnotationFilepath, testConfigPath),
		layerWithPath(modelspec.AnnotationFilepath, testWeightPath),
		layerWithPath(legacymodelspec.AnnotationFilepath, testGuidePath),
		{MediaType: modelspec.MediaTypeModelDocRaw, Digest: godigest.FromString("no annotation")},
	}

	tests := []struct {
		name     string
		patterns []string
		want     []string
		wantErr  bool
	}{
		{
			name:     "one pattern matches one layer",
			patterns: []string{testJSONPattern},
			want:     []string{testConfigPath},
		},
		{
			name:     "two patterns match the same layer",
			patterns: []string{testJSONPattern, "config.*"},
			want:     []string{testConfigPath},
		},
		{
			name:     "the same pattern two times",
			patterns: []string{testJSONPattern, testJSONPattern},
			want:     []string{testConfigPath},
		},
		{
			name:     "four patterns match all layers",
			patterns: []string{"**", testJSONPattern, "*.safetensors", "docs/*"},
			want:     []string{testConfigPath, testWeightPath, testGuidePath},
		},
		{
			name:     "the result keeps the manifest sequence",
			patterns: []string{"docs/**", testConfigPath},
			want:     []string{testConfigPath, testGuidePath},
		},
		{
			name:     "the legacy annotation gives the file path",
			patterns: []string{"**/*.md"},
			want:     []string{testGuidePath},
		},
		{
			name:     "no pattern matches",
			patterns: []string{"*.bin"},
			want:     []string{},
		},
		{
			name:     "an invalid pattern after a pattern that matches",
			patterns: []string{"**", "[invalid"},
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := matchLayers(layers, tt.patterns)
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, layerPaths(got))
		})
	}
}

// countingPullHooks counts the calls for each layer digest.
type countingPullHooks struct {
	before chan godigest.Digest
}

func (h *countingPullHooks) BeforePullLayer(desc ocispec.Descriptor, _ ocispec.Manifest) bool {
	h.before <- desc.Digest
	return false
}

func (h *countingPullHooks) AfterPullLayer(_ ocispec.Descriptor, _ bool, _ error) {}

func TestFetch_OverlappingPatterns_FetchesLayerOnce(t *testing.T) {
	mr := helpers.NewMockRegistry()
	defer mr.Close()

	files := []struct {
		path    string
		content string
	}{
		{path: testConfigPath, content: `{"name":"test"}`},
		{path: testWeightPath, content: "weights"},
	}

	manifest := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest}
	for _, file := range files {
		manifest.Layers = append(manifest.Layers, ocispec.Descriptor{
			MediaType:   modelspec.MediaTypeModelDocRaw,
			Digest:      godigest.Digest(mr.AddBlob([]byte(file.content))),
			Size:        int64(len(file.content)),
			Annotations: map[string]string{modelspec.AnnotationFilepath: file.path},
		})
	}
	mr.AddManifest("test/model:latest", manifest)

	// The buffer is larger than the number of calls before the fix.
	hooks := &countingPullHooks{before: make(chan godigest.Digest, 16)}

	cfg := config.NewFetch()
	cfg.PlainHTTP = true
	cfg.Output = t.TempDir()
	cfg.Hooks = hooks
	// The file config.json matches 4 patterns. The other file matches 1.
	cfg.Patterns = []string{"**", testJSONPattern, "config.*", testConfigPath}

	b := &backend{}
	require.NoError(t, b.Fetch(context.Background(), mr.Host()+"/test/model:latest", cfg))
	close(hooks.before)

	hookCalls := map[godigest.Digest]int{}
	for digest := range hooks.before {
		hookCalls[digest]++
	}

	for i, file := range files {
		digest := manifest.Layers[i].Digest

		got, err := os.ReadFile(filepath.Join(cfg.Output, file.path))
		require.NoError(t, err)
		assert.Equal(t, file.content, string(got))

		assert.Equal(t, 1, hookCalls[digest], "calls of BeforePullLayer for %s", file.path)
		assert.Equal(t, int64(1), mr.RequestCountByPath("/blobs/"+digest.String()),
			"requests to the registry for the blob of %s", file.path)
	}
}
