/*
 *     Copyright 2024 The ModelPack Authors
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
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestTar(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "archiver_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	filePath := filepath.Join(tmpDir, "testfile.txt")
	if err := os.WriteFile(filePath, []byte("hello"), 0644); err != nil {
		t.Fatalf("write file error: %v", err)
	}

	tarReader, err := Tar(filePath, tmpDir, "")
	if err != nil {
		t.Fatalf("Tar error: %v", err)
	}

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, tarReader); err != nil {
		t.Fatalf("copy tar error: %v", err)
	}

	if buf.Len() == 0 {
		t.Fatal("tar archive is empty")
	}
}

func TestUntar(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "archiver_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	filePath := filepath.Join(tmpDir, "testfile.txt")
	if err := os.WriteFile(filePath, []byte("hello"), 0644); err != nil {
		t.Fatalf("write file error: %v", err)
	}

	tarReader, err := Tar(filePath, tmpDir, "")
	if err != nil {
		t.Fatalf("Tar error: %v", err)
	}

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, tarReader); err != nil {
		t.Fatalf("copy tar error: %v", err)
	}

	extractDir, err := os.MkdirTemp("", "archiver_extracted")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(extractDir)

	if err := Untar(bytes.NewReader(buf.Bytes()), extractDir); err != nil {
		t.Fatalf("Untar error: %v", err)
	}

	extractedFile := filepath.Join(extractDir, filepath.Base(filePath))
	data, err := os.ReadFile(extractedFile)
	if err != nil {
		t.Fatalf("read extracted file error: %v", err)
	}

	if string(data) != "hello" {
		t.Errorf("expected 'hello', got '%s'", string(data))
	}
}

func TestTarDestPath(t *testing.T) {
	tmpDir := t.TempDir()

	filePath := filepath.Join(tmpDir, "notes", "testfile.txt")
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatalf("mkdir error: %v", err)
	}
	if err := os.WriteFile(filePath, []byte("hello"), 0o644); err != nil {
		t.Fatalf("write file error: %v", err)
	}

	// The destination path replaces the path relative to the working directory.
	tarReader, err := Tar(filePath, tmpDir, "docs/testfile.txt")
	if err != nil {
		t.Fatalf("Tar error: %v", err)
	}

	tr := tar.NewReader(tarReader)
	header, err := tr.Next()
	if err != nil {
		t.Fatalf("read tar header error: %v", err)
	}
	if header.Name != "docs/testfile.txt" {
		t.Errorf("expected header name 'docs/testfile.txt', got '%s'", header.Name)
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Errorf("expected only one entry in the archive, got error: %v", err)
	}
	if _, err := io.Copy(io.Discard, tarReader); err != nil {
		t.Fatalf("drain tar error: %v", err)
	}

	// The destination path is not supported for a directory.
	tarReader, err = Tar(filepath.Join(tmpDir, "notes"), tmpDir, "docs")
	if err != nil {
		t.Fatalf("Tar error: %v", err)
	}
	if _, err := io.Copy(io.Discard, tarReader); err == nil {
		t.Error("expected an error for a directory with a destination path")
	}
}
