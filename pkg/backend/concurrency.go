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

// concurrencyLimit returns the limit for the number of concurrent operations.
//
// The command line rejects a configured value below 1. A library caller can
// build the configuration by hand and leave the value at 0. A limit of 0 makes
// errgroup.Group.Go block forever, so the value 0 selects the fallback. A
// negative value keeps its errgroup meaning, which is no limit.
func concurrencyLimit(configured, fallback int) int {
	if configured == 0 {
		return fallback
	}

	return configured
}
