package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestImagePUTDoesNotPenalizeAccount(t *testing.T) {
	for _, status := range []int{401, 429, 503} {
		err := fmt.Errorf("%w: status=%d", errImageStoragePUT, status)
		if shouldRetryImageAccount(err) || isRateLimitErrorText(err) || isInvalidTokenErrorText(err) {
			t.Fatalf("misclassified storage error: %v", err)
		}
	}
}

func TestImagePUTRetryAndReuse(t *testing.T) {
	var calls atomic.Int32
	var first string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != "png" || r.Method != "PUT" {
			t.Error("body not replayed")
		}
		if calls.Add(1) == 1 {
			first = r.RemoteAddr
			w.WriteHeader(503)
			return
		}
		if first != r.RemoteAddr {
			t.Error("connection not reused")
		}
		w.WriteHeader(201)
	}))
	defer server.Close()
	if err := new(UpstreamClient).putImage(t.Context(), server.URL, []byte("png"), "image/png", 3*time.Second); err != nil || calls.Load() != 2 {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}

func TestImagePUTPermanentErrorAndDeadline(t *testing.T) {
	for _, status := range []int{403, 503} {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			io.Copy(io.Discard, r.Body)
			if status == 503 {
				<-r.Context().Done()
				return
			}
			w.WriteHeader(status)
		}))
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		err := new(UpstreamClient).putImage(ctx, server.URL+"?signature=private", []byte("png"), "image/png", time.Minute)
		cancel()
		server.Close()
		if calls.Load() != 1 || err == nil || strings.Contains(err.Error(), "private") || status == 503 && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%d calls=%d err=%v", status, calls.Load(), err)
		}
	}
}
