/*
 *     Copyright 2027 The ModelPack Authors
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
	"os"
	"path/filepath"
	"testing"

	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalpb "github.com/modelpack/modctl/internal/pb"
	"github.com/modelpack/modctl/pkg/backend/remote"
	"github.com/modelpack/modctl/pkg/iometrics"
	"github.com/modelpack/modctl/pkg/xattr"
	"github.com/modelpack/modctl/test/helpers"
)

// A retry must download the blob again when the first attempt received wrong
// bytes of the right length, and so must a later pull of the version that was
// on disk before.
func TestPullAndExtractFromRemote_CorruptedContentSameLength(t *testing.T) {
	output := t.TempDir()
	probe := filepath.Join(output, "probe")
	require.NoError(t, os.WriteFile(probe, nil, 0644))
	if err := xattr.Set(probe, xattr.MakeKey("probe"), []byte("1")); err != nil {
		t.Skip("filesystem does not support extended attributes")
	}

	mr := helpers.NewMockRegistry()
	defer mr.Close()
	src, err := remote.New(mr.Host()+"/test/model", remote.WithPlainHTTP(true))
	require.NoError(t, err)

	pull := func(content []byte) error {
		desc := ocispec.Descriptor{
			MediaType:   modelspec.MediaTypeModelWeightRaw,
			Digest:      godigest.FromBytes(content),
			Size:        int64(len(content)),
			Annotations: map[string]string{modelspec.AnnotationFilepath: "model.safetensors"},
		}
		pb := internalpb.NewProgressBar(&bytes.Buffer{})
		return pullAndExtractFromRemote(context.Background(), pb, "Pulling blob", src, output, desc, iometrics.NewTracker("pull"))
	}
	onDisk := func() string {
		content, err := os.ReadFile(filepath.Join(output, "model.safetensors"))
		require.NoError(t, err)
		return string(content)
	}

	v1, v2 := []byte("weights, v1"), []byte("weights, v2")
	mr.AddBlob(v1)
	require.NoError(t, pull(v1))

	mr.AddBlobWithDigest(godigest.FromBytes(v2).String(), bytes.Repeat([]byte("X"), len(v2)))
	require.ErrorContains(t, pull(v2), "digest")
	require.ErrorContains(t, pull(v2), "digest", "a second attempt must not accept the corrupted file")

	// The file holds neither version now, so going back to v1 must write it.
	require.NoError(t, pull(v1))
	assert.Equal(t, string(v1), onDisk())

	mr.AddBlob(v2)
	require.NoError(t, pull(v2))
	assert.Equal(t, string(v2), onDisk())
}
