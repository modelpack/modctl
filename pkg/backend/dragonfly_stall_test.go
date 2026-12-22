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
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	common "d7y.io/api/v2/pkg/apis/common/v2"
	dfdaemon "d7y.io/api/v2/pkg/apis/dfdaemon/v2"
	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	internalpb "github.com/modelpack/modctl/internal/pb"
	"github.com/modelpack/modctl/pkg/config"
)

const (
	dragonflyTestReference = "example.com/test/model:v1"
	dragonflyTestFile      = "weights.bin"
	dragonflyTestContent   = "0123456789"

	// dragonflyTestDeadline is the time after which a test stops to wait for
	// a download. A download that hangs then fails the test.
	dragonflyTestDeadline = 10 * time.Second
)

// dragonflyHandler writes the responses of 1 download task.
type dragonflyHandler func(*dfdaemon.DownloadTaskRequest, dfdaemon.DfdaemonDownload_DownloadTaskServer) error

// fakeDfdaemon is a Dragonfly daemon that answers each download task with the
// handler.
type fakeDfdaemon struct {
	dfdaemon.UnimplementedDfdaemonDownloadServer
	handler dragonflyHandler
}

func (f *fakeDfdaemon) DownloadTask(
	req *dfdaemon.DownloadTaskRequest,
	stream dfdaemon.DfdaemonDownload_DownloadTaskServer,
) error {
	return f.handler(req, stream)
}

// newFakeDfdaemonClient starts a fake Dragonfly daemon and returns a client
// that is connected to it.
func newFakeDfdaemonClient(t *testing.T, handler dragonflyHandler) dfdaemon.DfdaemonDownloadClient {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := grpc.NewServer()
	dfdaemon.RegisterDfdaemonDownloadServer(server, &fakeDfdaemon{handler: handler})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient(
		listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return dfdaemon.NewDfdaemonDownloadClient(conn)
}

func sendDragonflyStarted(stream dfdaemon.DfdaemonDownload_DownloadTaskServer) error {
	return stream.Send(&dfdaemon.DownloadTaskResponse{
		Response: &dfdaemon.DownloadTaskResponse_DownloadTaskStartedResponse{
			DownloadTaskStartedResponse: &dfdaemon.DownloadTaskStartedResponse{
				ContentLength: uint64(len(dragonflyTestContent)),
			},
		},
	})
}

func sendDragonflyPiece(stream dfdaemon.DfdaemonDownload_DownloadTaskServer, length uint64) error {
	return stream.Send(&dfdaemon.DownloadTaskResponse{
		Response: &dfdaemon.DownloadTaskResponse_DownloadPieceFinishedResponse{
			DownloadPieceFinishedResponse: &dfdaemon.DownloadPieceFinishedResponse{
				Piece: &common.Piece{Length: length},
			},
		},
	})
}

// waitForClient blocks until the client ends the download task.
func waitForClient(stream dfdaemon.DfdaemonDownload_DownloadTaskServer) error {
	<-stream.Context().Done()
	return stream.Context().Err()
}

// silentDragonfly accepts the download task and sends no response.
func silentDragonfly(
	_ *dfdaemon.DownloadTaskRequest,
	stream dfdaemon.DfdaemonDownload_DownloadTaskServer,
) error {
	return waitForClient(stream)
}

// startedThenSilentDragonfly sends the start response and no other response.
func startedThenSilentDragonfly(
	_ *dfdaemon.DownloadTaskRequest,
	stream dfdaemon.DfdaemonDownload_DownloadTaskServer,
) error {
	if err := sendDragonflyStarted(stream); err != nil {
		return err
	}

	return waitForClient(stream)
}

// pieceThenSilentDragonfly sends the start response, 1 piece response and no
// other response.
func pieceThenSilentDragonfly(
	_ *dfdaemon.DownloadTaskRequest,
	stream dfdaemon.DfdaemonDownload_DownloadTaskServer,
) error {
	if err := sendDragonflyStarted(stream); err != nil {
		return err
	}
	if err := sendDragonflyPiece(stream, 1); err != nil {
		return err
	}

	return waitForClient(stream)
}

// setDragonflyStallTimeout sets the stall timeout for 1 test.
func setDragonflyStallTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()

	previous := dragonflyStallTimeout
	dragonflyStallTimeout = timeout
	t.Cleanup(func() { dragonflyStallTimeout = previous })
}

// dragonflyDownload downloads the test layer to dir through client.
type dragonflyDownload func(ctx context.Context, client dfdaemon.DfdaemonDownloadClient, dir string) error

// dragonflyDownloads returns the download function of pull and of fetch.
func dragonflyDownloads(t *testing.T) map[string]dragonflyDownload {
	t.Helper()

	ref, err := ParseReference(dragonflyTestReference)
	require.NoError(t, err)

	desc := ocispec.Descriptor{
		MediaType: modelspec.MediaTypeModelWeightRaw,
		Digest:    godigest.FromString(dragonflyTestContent),
		Size:      int64(len(dragonflyTestContent)),
		Annotations: map[string]string{
			modelspec.AnnotationFilepath: dragonflyTestFile,
		},
	}

	newProgressBar := func() *internalpb.ProgressBar {
		pb := internalpb.NewProgressBar(io.Discard)
		pb.Start()
		t.Cleanup(pb.Stop)
		return pb
	}

	return map[string]dragonflyDownload{
		"pull": func(ctx context.Context, client dfdaemon.DfdaemonDownloadClient, dir string) error {
			cfg := config.NewPull()
			cfg.ExtractDir = dir
			return downloadAndExtractLayer(ctx, newProgressBar(), client, ref, desc, "", cfg)
		},
		"fetch": func(ctx context.Context, client dfdaemon.DfdaemonDownloadClient, dir string) error {
			cfg := config.NewFetch()
			cfg.Output = dir
			return downloadAndExtractFetchLayer(ctx, newProgressBar(), client, ref, desc, "", cfg)
		},
	}
}

// runDragonflyDownload returns the result of download. It fails the test if
// download does not return before the test deadline.
func runDragonflyDownload(t *testing.T, download func() error) error {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- download() }()

	select {
	case err := <-done:
		return err
	case <-time.After(dragonflyTestDeadline):
		t.Fatalf("the download did not return in %s", dragonflyTestDeadline)
		return nil
	}
}

func TestStallWatchdog_CancelsContextAfterTimeout(t *testing.T) {
	ctx, watchdog := newStallWatchdog(context.Background(), 100*time.Millisecond)
	defer watchdog.stop()

	select {
	case <-ctx.Done():
	case <-time.After(dragonflyTestDeadline):
		t.Fatal("the watchdog did not cancel the context")
	}

	err := watchdog.cause(ctx.Err())
	require.ErrorIs(t, err, errDragonflyStalled)
	assert.Contains(t, err.Error(), "no response for 100ms")
}

func TestStallWatchdog_ProgressStartsTimeAgain(t *testing.T) {
	ctx, watchdog := newStallWatchdog(context.Background(), 500*time.Millisecond)
	defer watchdog.stop()

	// 5 progress calls in 750ms. Each interval is shorter than the timeout.
	// The sum of the intervals is longer than the timeout.
	for range 5 {
		time.Sleep(150 * time.Millisecond)
		watchdog.progress()
	}
	require.NoError(t, ctx.Err(), "the watchdog canceled a download that showed progress")

	select {
	case <-ctx.Done():
	case <-time.After(dragonflyTestDeadline):
		t.Fatal("the watchdog did not cancel the context after the last progress")
	}
	require.ErrorIs(t, watchdog.cause(ctx.Err()), errDragonflyStalled)
}

func TestStallWatchdog_StopKeepsOriginalError(t *testing.T) {
	ctx, watchdog := newStallWatchdog(context.Background(), time.Hour)
	watchdog.stop()

	require.ErrorIs(t, ctx.Err(), context.Canceled)

	original := errors.New("original error")
	err := watchdog.cause(original)
	require.ErrorIs(t, err, original)
	assert.NotErrorIs(t, err, errDragonflyStalled)
}

func TestDragonflyDownload_DaemonWithoutResponse_ReturnsStallError(t *testing.T) {
	handlers := map[string]dragonflyHandler{
		"no response":                  silentDragonfly,
		"start response and no more":   startedThenSilentDragonfly,
		"1 piece response and no more": pieceThenSilentDragonfly,
	}

	for operation, download := range dragonflyDownloads(t) {
		for name, handler := range handlers {
			t.Run(operation+"/"+name, func(t *testing.T) {
				setDragonflyStallTimeout(t, 300*time.Millisecond)
				client := newFakeDfdaemonClient(t, handler)
				dir := t.TempDir()

				start := time.Now()
				err := runDragonflyDownload(t, func() error {
					return download(context.Background(), client, dir)
				})

				require.ErrorIs(t, err, errDragonflyStalled)
				assert.Contains(t, err.Error(), "no response for 300ms")
				assert.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond)
			})
		}
	}
}

func TestDragonflyDownload_SlowResponses_Completes(t *testing.T) {
	// The daemon sends 1 piece response each 300ms for 1.5s. Each interval is
	// shorter than the stall timeout of 1s. The full download is longer.
	slowDragonfly := func(
		req *dfdaemon.DownloadTaskRequest,
		stream dfdaemon.DfdaemonDownload_DownloadTaskServer,
	) error {
		if err := sendDragonflyStarted(stream); err != nil {
			return err
		}
		for range 5 {
			time.Sleep(300 * time.Millisecond)
			if err := sendDragonflyPiece(stream, 2); err != nil {
				return err
			}
		}

		return os.WriteFile(req.GetDownload().GetOutputPath(), []byte(dragonflyTestContent), 0o600)
	}

	for operation, download := range dragonflyDownloads(t) {
		t.Run(operation, func(t *testing.T) {
			setDragonflyStallTimeout(t, time.Second)
			client := newFakeDfdaemonClient(t, slowDragonfly)
			dir := t.TempDir()

			start := time.Now()
			err := runDragonflyDownload(t, func() error {
				return download(context.Background(), client, dir)
			})

			require.NoError(t, err)
			assert.Greater(t, time.Since(start), time.Second)

			content, err := os.ReadFile(filepath.Join(dir, dragonflyTestFile))
			require.NoError(t, err)
			assert.Equal(t, dragonflyTestContent, string(content))
		})
	}
}

func TestDragonflyDownload_CallerCancel_IsNotStallError(t *testing.T) {
	for operation, download := range dragonflyDownloads(t) {
		t.Run(operation, func(t *testing.T) {
			setDragonflyStallTimeout(t, time.Hour)
			client := newFakeDfdaemonClient(t, silentDragonfly)
			dir := t.TempDir()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			time.AfterFunc(200*time.Millisecond, cancel)

			err := runDragonflyDownload(t, func() error {
				return download(ctx, client, dir)
			})

			require.Error(t, err)
			assert.NotErrorIs(t, err, errDragonflyStalled)
			assert.Contains(t, err.Error(), context.Canceled.Error())
		})
	}
}
