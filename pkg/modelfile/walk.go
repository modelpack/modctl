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
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// maxFollowedDirLinks is the maximum number of symbolic links to directories
// that one scan of a workspace follows. Links that point to the same
// directories can make the number of paths much larger than the number of
// directories, so the scan needs a limit.
const maxFollowedDirLinks = MaxWorkspaceFileCount

// walkFunc is the function that walkWorkspace calls for each path.
type walkFunc func(path string, info os.FileInfo) error

// workspaceWalker holds the state of one scan of a workspace.
type workspaceWalker struct {
	root string
	fn   walkFunc
	// followed is the number of symbolic links to directories that the scan
	// followed.
	followed int
}

// walkWorkspace calls fn for root and for each file and directory below root,
// in lexical order. If fn returns filepath.SkipDir for a directory,
// walkWorkspace does not scan that directory.
//
// walkWorkspace is different from filepath.Walk in the handling of a symbolic
// link below root:
//   - For a link to a file, info describes the file, not the link. The build
//     reads the file through the link, so the size must be the size of the file.
//   - For a link to a directory, walkWorkspace scans that directory. The paths
//     below it start with the path of the link.
//   - A link without a target, and a link to a directory that contains the
//     link, are skipped with a warning.
func walkWorkspace(root string, fn walkFunc) error {
	info, err := os.Stat(root)
	if err != nil {
		return err
	}

	if err := fn(root, info); err != nil {
		if errors.Is(err, filepath.SkipDir) {
			return nil
		}

		return err
	}

	if !info.IsDir() {
		return nil
	}

	w := &workspaceWalker{root: root, fn: fn}
	return w.walkDir(root, []os.FileInfo{info})
}

// walkDir scans the directory dir. ancestors are dir and the directories that
// contain dir on the scanned path, with links replaced by their targets.
func (w *workspaceWalker) walkDir(dir string, ancestors []os.FileInfo) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			return err
		}

		if info.Mode()&os.ModeSymlink != 0 {
			// os.Stat gives the name of the link and the data of the target.
			info, err = os.Stat(path)
			if err != nil {
				w.warnSkipped(path, fmt.Sprintf("the target is not available (%v)", err))
				continue
			}

			if info.IsDir() {
				if containsFile(ancestors, info) {
					w.warnSkipped(path, "the target directory contains the link")
					continue
				}

				w.followed++
				if w.followed > maxFollowedDirLinks {
					return fmt.Errorf(
						"workspace exceeds maximum of %d symbolic links to directories",
						maxFollowedDirLinks,
					)
				}
			}
		}

		err = w.fn(path, info)
		if errors.Is(err, filepath.SkipDir) {
			if info.IsDir() {
				continue
			}

			// As in filepath.Walk, skip the remaining entries of dir.
			return nil
		}

		if err != nil {
			return err
		}

		if info.IsDir() {
			if err := w.walkDir(path, append(ancestors, info)); err != nil {
				return err
			}
		}
	}

	return nil
}

// warnSkipped tells the user that the scan does not use the symbolic link.
func (w *workspaceWalker) warnSkipped(path, reason string) {
	relPath, err := filepath.Rel(w.root, path)
	if err != nil {
		relPath = path
	}

	fmt.Fprintf(os.Stderr,
		"WARNING: modelfile: skipped the symbolic link %s: %s\n", relPath, reason)
}

// containsFile reports whether one of the files is the same file as info.
func containsFile(files []os.FileInfo, info os.FileInfo) bool {
	for _, file := range files {
		if os.SameFile(file, info) {
			return true
		}
	}

	return false
}
