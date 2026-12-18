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

package archiver

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// tarWriterFunc is the name of the goroutine that writes the archive in Tar.
const tarWriterFunc = "archiver.Tar.func1"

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

// TestTar_CloseBeforeEOF makes sure that, if the caller closes the reader
// before the end of the stream, the goroutine of Tar stops and closes the
// source file.
func TestTar_CloseBeforeEOF(t *testing.T) {
	const rounds = 20

	workDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// The files are larger than the data that the test reads. Thus the
	// goroutine of Tar is blocked on the pipe when the test closes the reader.
	srcDir := filepath.Join(workDir, "weights")
	if err := os.Mkdir(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}

	srcFile := filepath.Join(srcDir, "model.bin")
	for _, path := range []string{srcFile, filepath.Join(srcDir, "tokenizer.bin")} {
		if err := os.WriteFile(path, make([]byte, 1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name    string
		srcPath string
	}{
		{name: "file", srcPath: srcFile},
		{name: "directory", srcPath: srcDir},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			goroutinesBefore := countGoroutines(tarWriterFunc)

			for range rounds {
				reader, err := Tar(tt.srcPath, workDir)
				if err != nil {
					t.Fatalf("Tar error: %v", err)
				}

				if _, err := io.ReadFull(reader, make([]byte, 16)); err != nil {
					t.Fatalf("read tar error: %v", err)
				}

				if err := reader.Close(); err != nil {
					t.Fatalf("close tar error: %v", err)
				}
			}

			deadline := time.Now().Add(3 * time.Second)
			for {
				goroutines := countGoroutines(tarWriterFunc) - goroutinesBefore
				files := countOpenFiles(workDir)
				if goroutines <= 0 && files == 0 {
					return
				}

				if time.Now().After(deadline) {
					t.Fatalf(
						"%d goroutines of Tar are alive and %d source files are open",
						goroutines, files,
					)
				}

				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}
