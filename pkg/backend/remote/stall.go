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

package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultStallTimeout is the default stall timeout. The stall timeout is
	// the longest time that the transfer of a request body or of a response
	// body can make no progress.
	DefaultStallTimeout = 60 * time.Second

	// responseTimeoutFactor is the number of stall timeouts that a request
	// can wait for the response header. While modctl waits for the response
	// header, it cannot see if the registry makes progress. A registry can
	// need a long time before it sends the response header, for example to
	// get a blob from a different registry. Thus this wait gets more time
	// than a transfer that stops.
	responseTimeoutFactor = 10

	// defaultCommitRate is the lowest rate, in bytes per second, at which the
	// registry is expected to process a request body that it has received.
	// A registry can need a long time to verify and commit a large blob, so
	// the wait for the response becomes longer with the size of the body.
	defaultCommitRate = 16 << 20
)

// The phases of a request. A stall error shows the phase that made no progress.
const (
	phaseSend     = "sending the request"
	phaseResponse = "waiting for the response"
	phaseBody     = "reading the response body"
)

// stallError reports that a request made no progress for longer than limit.
type stallError struct {
	limit time.Duration
	phase string
}

func (e *stallError) Error() string {
	return fmt.Sprintf("no progress for %s while %s", e.limit, e.phase)
}

// stallCause returns the stall error that canceled ctx. If no stall error
// canceled ctx, it returns err.
func stallCause(ctx context.Context, err error) error {
	var stall *stallError
	if errors.As(context.Cause(ctx), &stall) {
		return stall
	}

	return err
}

// stallTimer cancels a request when a period without progress is longer than
// the limit of that period.
type stallTimer struct {
	cancel context.CancelCauseFunc

	mu       sync.Mutex
	timer    *time.Timer
	running  bool
	closed   bool
	deadline time.Time
	limit    time.Duration
	phase    string
}

func newStallTimer(cancel context.CancelCauseFunc) *stallTimer {
	return &stallTimer{cancel: cancel}
}

// start starts a period without progress. It replaces the current period.
func (s *stallTimer) start(limit time.Duration, phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return
	}

	s.running = true
	s.deadline = time.Now().Add(limit)
	s.limit = limit
	s.phase = phase
	if s.timer == nil {
		s.timer = time.AfterFunc(limit, s.expire)
	} else {
		s.timer.Reset(limit)
	}
}

// pause ends the current period. A later call to start starts a new period.
func (s *stallTimer) pause() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.running = false
	if s.timer != nil {
		s.timer.Stop()
	}
}

// close ends the current period and makes all later calls to start do nothing.
func (s *stallTimer) close() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.running = false
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
	}
}

// expire cancels the request, unless the period ended or started again while
// the timer fired.
func (s *stallTimer) expire() {
	s.mu.Lock()
	if !s.running || time.Now().Before(s.deadline) {
		s.mu.Unlock()
		return
	}

	err := &stallError{limit: s.limit, phase: s.phase}
	s.mu.Unlock()

	s.cancel(err)
}

// stallTransport is an http.RoundTripper that stops a request that makes no
// progress. It does not limit the total time of a request, so a large blob can
// take as long as necessary while data moves.
//
// These periods have a limit of timeout:
//   - from the start of the request to the first read of the request body;
//   - the write of each part of the request body to the connection;
//   - each read of the response body.
//
// The wait for the response header has a limit of responseTimeout. For a
// request without body, the wait starts at the start of the request. For a
// request with body, the wait starts when the request body is sent, and the
// limit is 1 second longer for each commitRate bytes of request body.
//
// The time that the caller needs between two reads of the response body, and
// the time to read the source of the request body, are not time on the
// connection. These times have no limit.
type stallTransport struct {
	base            http.RoundTripper
	timeout         time.Duration
	responseTimeout time.Duration
	commitRate      int64
}

// NewStallTransport returns an http.RoundTripper that sends each request with
// base and stops a request that makes no progress. The transfer of a request
// body or of a response body can make no progress for timeout. The wait for
// the response header can take 10 times timeout.
// If timeout is 0 or less, NewStallTransport returns base.
func NewStallTransport(base http.RoundTripper, timeout time.Duration) http.RoundTripper {
	if timeout <= 0 {
		return base
	}

	return &stallTransport{
		base:            base,
		timeout:         timeout,
		responseTimeout: responseTimeoutFactor * timeout,
		commitRate:      defaultCommitRate,
	}
}

// responseLimit returns the limit for the response header after the transport
// sent a request body of the given size.
func (t *stallTransport) responseLimit(sent int64) time.Duration {
	return t.responseTimeout + time.Duration(sent/t.commitRate)*time.Second
}

// RoundTrip implements http.RoundTripper.
func (t *stallTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	sendTimer := newStallTimer(cancel)

	// Use a copy, because RoundTrip must not change the request of the caller.
	req = req.WithContext(ctx)
	limit, phase := t.responseTimeout, phaseResponse
	if req.Body != nil && req.Body != http.NoBody {
		limit, phase = t.timeout, phaseSend
		req.Body = &stallRequestBody{ReadCloser: req.Body, transport: t, timer: sendTimer}
		// The base transport calls GetBody to send the request body again.
		if getBody := req.GetBody; getBody != nil {
			req.GetBody = func() (io.ReadCloser, error) {
				body, err := getBody()
				if err != nil {
					return nil, err
				}

				return &stallRequestBody{ReadCloser: body, transport: t, timer: sendTimer}, nil
			}
		}
	}

	sendTimer.start(limit, phase)
	resp, err := t.base.RoundTrip(req)
	// The base transport can continue to read the request body after it
	// returns. Such reads must not start a new period.
	sendTimer.close()
	if err != nil {
		err = stallCause(ctx, err)
		cancel(nil)
		return nil, err
	}

	if resp.Body == nil || resp.Body == http.NoBody {
		cancel(nil)
		return resp, nil
	}

	resp.Body = &stallResponseBody{
		ReadCloser: resp.Body,
		ctx:        ctx,
		cancel:     cancel,
		timer:      newStallTimer(cancel),
		limit:      t.timeout,
	}

	return resp, nil
}

// stallRequestBody watches the time that the base transport needs to write
// each part of the request body to the connection.
type stallRequestBody struct {
	io.ReadCloser
	transport *stallTransport
	timer     *stallTimer
	sent      atomic.Int64
}

func (b *stallRequestBody) Read(p []byte) (int, error) {
	// The base transport wrote the previous part and asks for the next part.
	b.timer.pause()
	n, err := b.ReadCloser.Read(p)
	sent := b.sent.Add(int64(n))
	if err != nil {
		// No more parts follow. The base transport now waits for the response.
		b.timer.start(b.transport.responseLimit(sent), phaseResponse)
	} else {
		b.timer.start(b.transport.timeout, phaseSend)
	}

	return n, err
}

func (b *stallRequestBody) Close() error {
	b.timer.start(b.transport.responseLimit(b.sent.Load()), phaseResponse)
	return b.ReadCloser.Close()
}

// stallResponseBody watches the time that each read of the response body waits
// for data from the connection.
type stallResponseBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *stallTimer
	limit  time.Duration
}

func (b *stallResponseBody) Read(p []byte) (int, error) {
	b.timer.start(b.limit, phaseBody)
	n, err := b.ReadCloser.Read(p)
	b.timer.pause()
	if err != nil && !errors.Is(err, io.EOF) {
		err = stallCause(b.ctx, err)
	}

	return n, err
}

func (b *stallResponseBody) Close() error {
	b.timer.close()
	err := b.ReadCloser.Close()
	b.cancel(nil)
	return err
}
