package repo

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/repo/blob/throttling"
)

func TestThrottledConnPacesWritesAndReads(t *testing.T) {
	t.Parallel()

	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	const rate = 1 << 20 // 1 MiB/s

	tc := newThrottledConn(client, newLimiter(rate), newLimiter(rate))

	payload := make([]byte, 512<<10)

	go func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(server, int64(len(payload))))
		_, _ = server.Write(payload)
	}()

	start := time.Now()
	n, err := tc.Write(payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)

	// the first burst is free, the rest is paced
	minimum := time.Duration(float64(len(payload)-throttledConnBurst) / rate * float64(time.Second))
	require.GreaterOrEqual(t, time.Since(start), minimum*9/10)

	start = time.Now()
	got, err := io.ReadAll(io.LimitReader(tc, int64(len(payload))))
	require.NoError(t, err)
	require.Len(t, got, len(payload))
	require.GreaterOrEqual(t, time.Since(start), minimum*9/10)
}

func TestThrottledDialerOnlyWhenLimited(t *testing.T) {
	t.Parallel()

	require.Nil(t, throttledDialer("dns:host:1", nil))
	require.Nil(t, throttledDialer("dns:host:1", &throttling.Limits{ReadsPerSecond: 5}))
	require.NotNil(t, throttledDialer("dns:host:1", &throttling.Limits{UploadBytesPerSecond: 1000}))
	require.NotNil(t, throttledDialer("unix:/tmp/sock", &throttling.Limits{DownloadBytesPerSecond: 1000}))
}

func TestThrottledConnCloseEndsPacing(t *testing.T) {
	t.Parallel()

	client, server := net.Pipe()
	defer server.Close()

	// at 1 byte per second, the second burst would wait for 18 hours
	tc := newThrottledConn(client, newLimiter(1), nil)

	firstBurst := make(chan struct{})

	go func() {
		_, _ = io.CopyN(io.Discard, server, throttledConnBurst)

		close(firstBurst)

		_, _ = io.Copy(io.Discard, server)
	}()

	done := make(chan error, 1)

	go func() {
		_, err := tc.Write(make([]byte, 2*throttledConnBurst))
		done <- err
	}()

	<-firstBurst
	require.NoError(t, tc.Close())

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Write still waits for its pacing after Close")
	}
}
