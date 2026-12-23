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
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
)

// maxJSONSniffSize bounds what is read from a file whose name does not say what
// it is. A JSON document larger than this is left to the size fallback rather
// than read to prove a point.
const maxJSONSniffSize int64 = 8 * 1024 * 1024

// InferFileTypeWithContent returns the type of the file at path, using the
// name first and the content only when the name says nothing.
//
// It is the single rule both callers use: attach and upload through
// getProcessor, and the workspace scan behind `modelfile generate`. The caller
// passes the FileInfo it already has so the content check never opens a file
// that is not a regular file of a reasonable size.
func InferFileTypeWithContent(path string, info os.FileInfo) FileType {
	if fileType, ok := FileTypeFromName(filepath.Base(path)); ok {
		return fileType
	}
	if LooksLikeJSONFile(path, info) {
		return FileTypeConfig
	}
	if info != nil && SizeShouldBeWeightFile(info.Size()) {
		return FileTypeModel
	}
	return FileTypeCode
}

// LooksLikeJSONFile reports whether the file holds one JSON object or array.
//
// It is a fallback for files whose name carries no usable extension, so it
// answers only for whole documents: a file with leading whitespace and then a
// `{` or `[` that parses is JSON, and anything else, including a bare scalar
// such as `123`, is not treated as a config.
//
// The caller supplies the FileInfo it already has, and the mode and size are
// checked before the file is opened: os.Open on a named pipe blocks until a
// writer appears, so a FIFO must be rejected without being opened.
func LooksLikeJSONFile(path string, info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() || info.Size() > maxJSONSniffSize {
		return false
	}

	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxJSONSniffSize))
	if err != nil {
		return false
	}

	trimmed := bytes.TrimLeft(data, " \t\r\n")
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}

	return json.Valid(trimmed)
}
