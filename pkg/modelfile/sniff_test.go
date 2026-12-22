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
	"runtime"
	"syscall"
	"testing"
	"time"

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
			info, statErr := os.Stat(fp)
			require.NoError(t, statErr)
			assert.Equal(t, tt.want, LooksLikeJSONFile(fp, info))
		})
	}

	t.Run("missing file", func(t *testing.T) {
		assert.False(t, LooksLikeJSONFile(filepath.Join(tempDir, "nope"), nil))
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

// A named pipe must be rejected from its FileInfo alone. Opening one blocks
// until a writer appears, which is how a scan of a directory holding a FIFO
// used to hang.
func TestLooksLikeJSONFileRejectsNamedPipeWithoutOpening(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("named pipes are not creatable this way on Windows")
	}

	fifo := filepath.Join(t.TempDir(), "pipe")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	info, err := os.Stat(fifo)
	require.NoError(t, err)
	require.False(t, info.Mode().IsRegular())

	done := make(chan bool, 1)
	go func() { done <- LooksLikeJSONFile(fifo, info) }()

	select {
	case got := <-done:
		assert.False(t, got, "a named pipe is not a JSON document")
	case <-time.After(3 * time.Second):
		t.Fatal("LooksLikeJSONFile blocked on a named pipe instead of rejecting it from FileInfo")
	}

	assert.Equal(t, FileTypeCode, InferFileTypeWithContent(fifo, info))
}

// The size limit is part of the rule: a file over it is not read to prove a
// point, even when the start of it looks like JSON.
func TestLooksLikeJSONFileIgnoresOversizedFile(t *testing.T) {
	dir := t.TempDir()

	small := filepath.Join(dir, "params")
	require.NoError(t, os.WriteFile(small, []byte(`{"hidden_size": 768}`), 0o600))
	smallInfo, err := os.Stat(small)
	require.NoError(t, err)
	require.True(t, LooksLikeJSONFile(small, smallInfo))
	assert.Equal(t, FileTypeConfig, InferFileTypeWithContent(small, smallInfo))

	big := filepath.Join(dir, "big-params")
	f, err := os.Create(big)
	require.NoError(t, err)
	_, err = f.WriteString(`{"hidden_size": 768}`)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(maxJSONSniffSize+1))
	require.NoError(t, f.Close())

	bigInfo, err := os.Stat(big)
	require.NoError(t, err)
	assert.False(t, LooksLikeJSONFile(big, bigInfo), "a file over the sniff limit must not be read")
	assert.Equal(t, FileTypeCode, InferFileTypeWithContent(big, bigInfo))
}

// Decision recorded rather than left implicit: a JSON document that starts
// with a UTF-8 byte order mark is not recognised, because the rule looks at
// the first non-whitespace byte and a BOM is not whitespace.
func TestLooksLikeJSONFileRejectsByteOrderMark(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "params")
	require.NoError(t, os.WriteFile(fp, append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"hidden_size": 768}`)...), 0o600))

	info, err := os.Stat(fp)
	require.NoError(t, err)
	assert.False(t, LooksLikeJSONFile(fp, info))
	assert.Equal(t, FileTypeCode, InferFileTypeWithContent(fp, info))
}

// The name stays authoritative: a file named like a config is a config even
// when its content is not JSON, and a name that says nothing falls back to the
// content through the same function both callers use.
func TestInferFileTypeWithContent(t *testing.T) {
	dir := t.TempDir()

	write := func(t *testing.T, name, content string) (string, os.FileInfo) {
		t.Helper()
		fp := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(fp, []byte(content), 0o600))
		info, err := os.Stat(fp)
		require.NoError(t, err)
		return fp, info
	}

	namedConfig, namedConfigInfo := write(t, "config.yaml", "not: json")
	assert.Equal(t, FileTypeConfig, InferFileTypeWithContent(namedConfig, namedConfigInfo))

	namelessJSON, namelessJSONInfo := write(t, "params", `{"hidden_size": 768}`)
	assert.Equal(t, FileTypeConfig, InferFileTypeWithContent(namelessJSON, namelessJSONInfo))

	namelessCode, namelessCodeInfo := write(t, "main", "package main\n")
	assert.Equal(t, FileTypeCode, InferFileTypeWithContent(namelessCode, namelessCodeInfo))

	// The size fallback still applies once the content is not a JSON document.
	bigCode, _ := write(t, "weights", "not json")
	require.NoError(t, os.Truncate(bigCode, WeightFileSizeThreshold+1))
	bigCodeInfo, err := os.Stat(bigCode)
	require.NoError(t, err)
	assert.Equal(t, FileTypeModel, InferFileTypeWithContent(bigCode, bigCodeInfo))
}
