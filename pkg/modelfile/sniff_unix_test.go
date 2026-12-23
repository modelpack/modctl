//go:build unix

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
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A named pipe must be rejected from its FileInfo alone. Opening one blocks
// until a writer appears, which is how a scan of a directory holding a FIFO
// used to hang.
func TestLooksLikeJSONFileRejectsNamedPipeWithoutOpening(t *testing.T) {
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
