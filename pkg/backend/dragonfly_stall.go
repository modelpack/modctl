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

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

// dragonflyStallTimeout is the longest time that modctl waits for the next
// response of a Dragonfly download. The Dragonfly daemon sends a response when
// the download starts and when a piece is complete. The default piece timeout
// of the Dragonfly daemon is 360 seconds, so the stall timeout is longer.
//
// It is a variable so that a test can set a shorter time.
var dragonflyStallTimeout = 10 * time.Minute

// errDragonflyStalled reports that the Dragonfly daemon sent no response for
// longer than the stall timeout.
var errDragonflyStalled = errors.New("dragonfly download stalled")

// stallWatchdog cancels a context when a download shows no progress for longer
// than the timeout.
type stallWatchdog struct {
	timeout time.Duration
	timer   *time.Timer
	cancel  context.CancelFunc
	stalled atomic.Bool
}

// newStallWatchdog returns a child context of ctx and the watchdog that
// cancels the child context. The time starts at once. The caller must call
// stop when the download ends.
func newStallWatchdog(
	ctx context.Context,
	timeout time.Duration,
) (context.Context, *stallWatchdog) {
	ctx, cancel := context.WithCancel(ctx)
	w := &stallWatchdog{timeout: timeout, cancel: cancel}
	w.timer = time.AfterFunc(timeout, func() {
		w.stalled.Store(true)
		cancel()
	})

	return ctx, w
}

// progress starts the time again. Call it for each response of the download.
func (w *stallWatchdog) progress() {
	w.timer.Reset(w.timeout)
}

// stop stops the watchdog and releases the child context.
func (w *stallWatchdog) stop() {
	w.timer.Stop()
	w.cancel()
}

// cause returns the stall error if the watchdog canceled the download.
// Otherwise it returns err.
func (w *stallWatchdog) cause(err error) error {
	if w.stalled.Load() {
		return fmt.Errorf("%w: no response for %s", errDragonflyStalled, w.timeout)
	}

	return err
}
