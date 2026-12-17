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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLooksLikeJSONFile(t *testing.T) {
	tempDir := t.TempDir()

	write := func(t *testing.T, name string, content []byte) string {
		t.Helper()
		fp := filepath.Join(tempDir, name)
		require.NoError(t, os.WriteFile(fp, content, 0o600))
		return fp
	}

	tests := []struct {
		name    string
		content []byte
		want    bool
	}{
		{"object", []byte(`{"hidden_size": 768}`), true},
		{"array", []byte(`[{"a": 1}]`), true},
		{"leading whitespace", []byte("\n\t  {\"a\": 1}\n"), true},
		{"nested", []byte(`{"a": {"b": [1, 2, {"c": null}]}}`), true},
		{"empty file", nil, false},
		{"whitespace only", []byte("   \n\t\n"), false},
		{"plain text", []byte("just some notes\n"), false},
		{"python source", []byte("def f():\n    return {'a': 1}\n"), false},
		{"bare scalar", []byte("123"), false},
		{"bare string", []byte(`"a"`), false},
		{"truncated object", []byte(`{"a": 1`), false},
		{"binary with nul", []byte{0x00, 0x01, 0x02, '{', '}'}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := write(t, "file", tt.content)
			assert.Equal(t, tt.want, LooksLikeJSONFile(fp))
		})
	}

	t.Run("missing file", func(t *testing.T) {
		assert.False(t, LooksLikeJSONFile(filepath.Join(tempDir, "nope")))
	})
}

func TestHasKnownFileType(t *testing.T) {
	tests := []struct {
		filename string
		want     bool
	}{
		{"config.json", true},
		{"model.safetensors", true},
		{"script.py", true},
		{"notes.md", true},
		{"vocab.txt", true},
		{"params", false},
		{"tokenizer_config", false},
	}

	for _, tt := range tests {
		t.Run(tt.filename, func(t *testing.T) {
			assert.Equal(t, tt.want, HasKnownFileType(tt.filename))
		})
	}
}
