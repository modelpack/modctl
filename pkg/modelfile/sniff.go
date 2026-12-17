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
)

// maxJSONSniffSize bounds what is read from a file whose name does not say what
// it is. A JSON document larger than this is left to the size fallback rather
// than read to prove a point.
const maxJSONSniffSize int64 = 8 * 1024 * 1024

// LooksLikeJSONFile reports whether the file holds one JSON object or array.
//
// It is a fallback for files whose name carries no usable extension, so it
// answers only for whole documents: a file with leading whitespace and then a
// `{` or `[` that parses is JSON, and anything else, including a bare scalar
// such as `123`, is not treated as a config.
func LooksLikeJSONFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxJSONSniffSize {
		return false
	}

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
