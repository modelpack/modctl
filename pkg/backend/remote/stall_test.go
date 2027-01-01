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
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

const (
	// testStallTimeout is the stall timeout of the tests.
	testStallTimeout = 300 * time.Millisecond
	// testResponseTimeout is the limit for the response header in the tests.
	testResponseTimeout = 4 * testStallTimeout
	// testDeadline stops a request if the stall timeout does not stop it.
	testDeadline = 20 * time.Second
	// testCommitRate makes the wait for the response 1 second longer for
	// each MiB of request body.
	testCommitRate = 1 << 20
)

// newStallClient returns an HTTP client that uses a stallTransport with the
// stall timeout of the tests.
func newStallClient(t *testing.T) *http.Client {
	t.Helper()
	base := &http.Transport{}
	t.Cleanup(base.CloseIdleConnections)
	return &http.Client{
		Transport: &stallTransport{
			base:            base,
			timeout:         testStallTimeout,
			responseTimeout: testResponseTimeout,
			commitRate:      testCommitRate,
		},
	}
}

// newStallServer starts a test server. The handler can wait on the returned
// channel to stall. The channel closes before the server stops.
func newStallServer(
	t *testing.T,
	handler func(w http.ResponseWriter, r *http.Request, release <-chan struct{}),
) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(w, r, release)
	}))
	// Cleanup functions run in reverse order: release the handlers first.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv
}

func newTestRequest(t *testing.T, method, url string, body io.Reader) *http.Request {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	require.NoError(t, err)
	return req
}

// requireStall checks that err is a stall error of the given phase and limit.
func requireStall(t *testing.T, err error, phase string, limit time.Duration) {
	t.Helper()
	var stall *stallError
	require.ErrorAs(t, err, &stall)
	require.Equal(t, phase, stall.phase)
	require.Equal(t, limit, stall.limit)
}

func TestStallTransport_NoResponse(t *testing.T) {
	srv := newStallServer(t, func(_ http.ResponseWriter, _ *http.Request, release <-chan struct{}) {
		<-release
	})

	start := time.Now()
	_, err := newStallClient(t).Do(newTestRequest(t, http.MethodGet, srv.URL, nil))
	requireStall(t, err, phaseResponse, testResponseTimeout)
	require.GreaterOrEqual(t, time.Since(start), testResponseTimeout)
}

func TestStallTransport_SlowResponseHeader(t *testing.T) {
	// The server needs 2 stall timeouts to send the response header. That is
	// shorter than the limit for the response header.
	const headerTime = 2 * testStallTimeout
	require.Less(t, headerTime, testResponseTimeout)

	srv := newStallServer(t, func(w http.ResponseWriter, _ *http.Request, release <-chan struct{}) {
		select {
		case <-time.After(headerTime):
		case <-release:
		}
		_, _ = w.Write([]byte("data"))
	})

	resp, err := newStallClient(t).Do(newTestRequest(t, http.MethodGet, srv.URL, nil))
	require.NoError(t, err)
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "data", string(data))
}

func TestStallTransport_NoTLSHandshake(t *testing.T) {
	// The listener accepts connections and never sends data.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			conn.Close()
		}
	})

	req := newTestRequest(t, http.MethodGet, "https://"+ln.Addr().String(), nil)
	_, err = newStallClient(t).Do(req)
	requireStall(t, err, phaseResponse, testResponseTimeout)
}

func TestStallTransport_ResponseBodyStops(t *testing.T) {
	srv := newStallServer(t, func(w http.ResponseWriter, _ *http.Request, release <-chan struct{}) {
		w.Header().Set("Content-Length", "1024")
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		<-release
	})

	resp, err := newStallClient(t).Do(newTestRequest(t, http.MethodGet, srv.URL, nil))
	require.NoError(t, err)
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	require.Equal(t, "partial", string(data))
	requireStall(t, err, phaseBody, testStallTimeout)
}

func TestStallTransport_SlowResponseBody(t *testing.T) {
	// The response takes longer than the stall timeout, but data arrives
	// continuously.
	const (
		parts    = 40
		interval = 20 * time.Millisecond
	)
	require.Greater(t, parts*interval, 2*testStallTimeout)

	srv := newStallServer(t, func(w http.ResponseWriter, _ *http.Request, _ <-chan struct{}) {
		for range parts {
			_, _ = w.Write([]byte("0123456789"))
			w.(http.Flusher).Flush()
			time.Sleep(interval)
		}
	})

	resp, err := newStallClient(t).Do(newTestRequest(t, http.MethodGet, srv.URL, nil))
	require.NoError(t, err)
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Len(t, data, parts*10)
}

func TestStallTransport_SlowCaller(t *testing.T) {
	// The caller waits longer than the stall timeout between two reads.
	srv := newStallServer(t, func(w http.ResponseWriter, _ *http.Request, _ <-chan struct{}) {
		_, _ = w.Write(bytes.Repeat([]byte("a"), 3000))
	})

	resp, err := newStallClient(t).Do(newTestRequest(t, http.MethodGet, srv.URL, nil))
	require.NoError(t, err)
	defer resp.Body.Close()

	buf := make([]byte, 1000)
	for range 3 {
		_, err := io.ReadFull(resp.Body, buf)
		require.NoError(t, err)
		time.Sleep(2 * testStallTimeout)
	}

	_, err = resp.Body.Read(buf)
	require.ErrorIs(t, err, io.EOF)
}

func TestStallTransport_RequestBodyNotRead(t *testing.T) {
	// The server does not read the request body, so the connection fills.
	srv := newStallServer(t, func(_ http.ResponseWriter, _ *http.Request, release <-chan struct{}) {
		<-release
	})

	const size = 256 << 20
	t.Run("request with Content-Length", func(t *testing.T) {
		req := newTestRequest(t, http.MethodPut, srv.URL, io.LimitReader(zeroReader{}, size))
		req.ContentLength = size
		_, err := newStallClient(t).Do(req)
		requireStall(t, err, phaseSend, testStallTimeout)
	})

	t.Run("request with chunked encoding", func(t *testing.T) {
		req := newTestRequest(t, http.MethodPut, srv.URL, io.LimitReader(zeroReader{}, size))
		_, err := newStallClient(t).Do(req)
		requireStall(t, err, phaseSend, testStallTimeout)
	})
}

func TestStallTransport_SlowCommit(t *testing.T) {
	// The server reads the request body and then needs 5 stall timeouts to
	// send the response. That is longer than the limit for the response
	// header of the tests.
	const commitTime = 5 * testStallTimeout
	require.Greater(t, commitTime, testResponseTimeout)

	srv := newStallServer(t, func(w http.ResponseWriter, r *http.Request, release <-chan struct{}) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(commitTime):
		case <-release:
		}
		w.WriteHeader(http.StatusCreated)
	})

	t.Run("large request body", func(t *testing.T) {
		// 2 MiB of request body add 2 seconds to the wait for the response.
		body := io.LimitReader(zeroReader{}, 2*testCommitRate)
		resp, err := newStallClient(t).Do(newTestRequest(t, http.MethodPut, srv.URL, body))
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusCreated, resp.StatusCode)
	})

	t.Run("small request body", func(t *testing.T) {
		body := strings.NewReader("small")
		_, err := newStallClient(t).Do(newTestRequest(t, http.MethodPut, srv.URL, body))
		requireStall(t, err, phaseResponse, testResponseTimeout)
	})
}

func TestStallTransport_SlowRequestSource(t *testing.T) {
	// The source of the request body needs longer than the stall timeout.
	srv := newStallServer(t, func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
		data, _ := io.ReadAll(r.Body)
		_, _ = w.Write(data)
	})

	body := &slowReader{delay: 2 * testStallTimeout, parts: []string{"first ", "second"}}
	resp, err := newStallClient(t).Do(newTestRequest(t, http.MethodPut, srv.URL, body))
	require.NoError(t, err)
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "first second", string(data))
}

func TestStallTransport_CallerCancels(t *testing.T) {
	srv := newStallServer(t, func(_ http.ResponseWriter, _ *http.Request, release <-chan struct{}) {
		<-release
	})

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(testStallTimeout/10, cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	require.NoError(t, err)

	_, err = newStallClient(t).Do(req)
	require.ErrorIs(t, err, context.Canceled)
	var stall *stallError
	require.False(t, errors.As(err, &stall), "a cancel of the caller is not a stall")
}

func TestStallTransport_ReleasesContext(t *testing.T) {
	newTransport := func(resp *http.Response, err error) (*stallTransport, *context.Context) {
		var ctx context.Context
		base := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			ctx = req.Context()
			return resp, err
		})
		return &stallTransport{
			base:            base,
			timeout:         testStallTimeout,
			responseTimeout: testResponseTimeout,
			commitRate:      testCommitRate,
		}, &ctx
	}

	t.Run("after the response body closes", func(t *testing.T) {
		body := io.NopCloser(strings.NewReader("data"))
		transport, ctx := newTransport(&http.Response{Body: body}, nil)
		resp, err := transport.RoundTrip(newTestRequest(t, http.MethodGet, "http://registry", nil))
		require.NoError(t, err)
		require.NoError(t, (*ctx).Err())

		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, "data", string(data))
		require.NoError(t, (*ctx).Err())

		require.NoError(t, resp.Body.Close())
		require.Error(t, (*ctx).Err())
	})

	t.Run("after a response without body", func(t *testing.T) {
		transport, ctx := newTransport(&http.Response{Body: http.NoBody}, nil)
		_, err := transport.RoundTrip(newTestRequest(t, http.MethodHead, "http://registry", nil))
		require.NoError(t, err)
		require.Error(t, (*ctx).Err())
	})

	t.Run("after an error", func(t *testing.T) {
		failure := errors.New("failure")
		transport, ctx := newTransport(nil, failure)
		_, err := transport.RoundTrip(newTestRequest(t, http.MethodGet, "http://registry", nil))
		require.ErrorIs(t, err, failure)
		require.Error(t, (*ctx).Err())
	})
}

func TestStallTransport_ReusesConnection(t *testing.T) {
	srv := newStallServer(t, func(w http.ResponseWriter, _ *http.Request, _ <-chan struct{}) {
		_, _ = w.Write([]byte("data"))
	})

	client := newStallClient(t)
	for i := range 3 {
		var reused bool
		req := newTestRequest(t, http.MethodGet, srv.URL, nil)
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
		}))

		resp, err := client.Do(req)
		require.NoError(t, err)
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, i > 0, reused, "request %d", i)
	}
}

func TestStallTransport_ResponseLimit(t *testing.T) {
	transport, ok := NewStallTransport(&http.Transport{}, time.Minute).(*stallTransport)
	require.True(t, ok)
	require.Equal(t, 10*time.Minute, transport.responseLimit(0))
	require.Equal(t, 10*time.Minute, transport.responseLimit(defaultCommitRate-1))
	require.Equal(t, 10*time.Minute+time.Second, transport.responseLimit(defaultCommitRate))
	// 100 GiB of request body add 6400 seconds.
	require.Equal(t, 10*time.Minute+6400*time.Second, transport.responseLimit(100<<30))
}

func TestNewStallTransport(t *testing.T) {
	base := &http.Transport{}
	require.Same(t, http.RoundTripper(base), NewStallTransport(base, 0))
	require.Same(t, http.RoundTripper(base), NewStallTransport(base, -time.Second))

	transport, ok := NewStallTransport(base, time.Minute).(*stallTransport)
	require.True(t, ok)
	require.Equal(t, time.Minute, transport.timeout)
	require.Equal(t, 10*time.Minute, transport.responseTimeout)
	require.Equal(t, int64(defaultCommitRate), transport.commitRate)
}

// TestNew_StallTimeout checks that the repository client of New stops a blob
// download that stalls.
func TestNew_StallTimeout(t *testing.T) {
	content := bytes.Repeat([]byte("b"), 4096)
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}

	srv := newStallServer(t, func(w http.ResponseWriter, r *http.Request, release <-chan struct{}) {
		if !strings.HasSuffix(r.URL.Path, "/blobs/"+desc.Digest.String()) {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Length", "4096")
		_, _ = w.Write(content[:1024])
		w.(http.Flusher).Flush()
		<-release
	})

	repo, err := New(
		strings.TrimPrefix(srv.URL, "http://")+"/test/model",
		WithPlainHTTP(true),
		WithStallTimeout(testStallTimeout),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	reader, err := repo.Blobs().Fetch(ctx, desc)
	require.NoError(t, err)
	defer reader.Close()

	data, err := io.ReadAll(reader)
	require.Len(t, data, 1024)
	requireStall(t, err, phaseBody, testStallTimeout)
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// zeroReader is a reader that never ends.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// slowReader returns its parts one at a time. It waits before each part.
type slowReader struct {
	delay time.Duration
	parts []string
}

func (r *slowReader) Read(p []byte) (int, error) {
	if len(r.parts) == 0 {
		return 0, io.EOF
	}

	time.Sleep(r.delay)
	n := copy(p, r.parts[0])
	r.parts = r.parts[1:]
	return n, nil
}
