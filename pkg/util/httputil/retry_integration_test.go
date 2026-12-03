package httputil

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestGet_FinalResponseBodyReadable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "not ready")
	}))
	defer srv.Close()
	old := waitForRetry
	waitForRetry = func(context.Context, time.Duration) error { return nil }
	t.Cleanup(func() { waitForRetry = old })
	resp, err := Get(context.Background(), nil, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("final response body is not readable: %v", err)
	}
	if string(body) != "not ready" {
		t.Fatalf("body=%q", body)
	}
}

func TestShouldRetry_PermanentURLFailure(t *testing.T) {
	err := &url.Error{Op: "Get", URL: "https://example.com", Err: errors.New("certificate verification failed")}
	if shouldRetry(context.Background(), nil, err) {
		t.Fatal("permanent TLS failure must not be retried")
	}
}

func TestGet_TransientResponsesThenSuccess(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_, _ = io.WriteString(w, "release")
		}
	}))
	defer srv.Close()
	var delays []time.Duration
	old := waitForRetry
	waitForRetry = func(_ context.Context, d time.Duration) error { delays = append(delays, d); return nil }
	t.Cleanup(func() { waitForRetry = old })
	resp, err := Get(context.Background(), nil, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "release" || calls.Load() != 3 {
		t.Fatalf("body=%q calls=%d", body, calls.Load())
	}
	if len(delays) != 2 || delays[0] != 2*time.Second || delays[1] != 4*time.Second {
		t.Fatalf("delays=%v", delays)
	}
}

func TestGet_NoTrailingDelayAndPermanentResponse(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			var waits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
			}))
			defer srv.Close()
			old := waitForRetry
			waitForRetry = func(_ context.Context, _ time.Duration) error { waits.Add(1); return nil }
			t.Cleanup(func() { waitForRetry = old })
			resp, err := Get(context.Background(), nil, srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			wantCalls, wantWaits := int32(1), int32(0)
			if status == http.StatusNotFound {
				wantCalls, wantWaits = 4, 3
			}
			if calls.Load() != wantCalls || waits.Load() != wantWaits {
				t.Fatalf("calls=%d waits=%d", calls.Load(), waits.Load())
			}
		})
	}
}

func TestGet_CancelRetryWait(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	entered := make(chan struct{})
	old := waitForRetry
	waitForRetry = func(ctx context.Context, _ time.Duration) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	t.Cleanup(func() { waitForRetry = old })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := Get(ctx, nil, srv.URL); done <- err }()
	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("HTTP retry ignored cancellation")
	}
}
