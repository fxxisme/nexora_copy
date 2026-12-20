package app

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestImageTaskInterruptionPreservesTimeoutStage(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	queue := imageQueueDeadline(ctx.Err(), "image_account_queue_timeout", "等待可用生图账号", time.Now().Add(-time.Minute))
	if status, err := imageTaskInterruption(ctx, queue, false); status != "error" || err != queue {
		t.Fatalf("lost timeout stage: %s %v", status, err)
	}
	if status, err := imageTaskInterruption(ctx, nil, true); status != "error" || imageGenerationErrorDetails(err).Code != "image_storage_timeout" {
		t.Fatalf("storage timeout: %s %v", status, err)
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if status, err := imageTaskInterruption(canceled, queue, false); status != "canceled" || err.Error() != "canceled" {
		t.Fatalf("explicit cancellation: %s %v", status, err)
	}
}

func TestCollectImageTaskGenerationsContinuesAfterSlotFailure(t *testing.T) {
	firstFailure := errors.New("first slot failed")
	attempts := 0
	items, err := collectImageTaskGenerations(context.Background(), 3, 1, func(context.Context) ([]upstreamImageResult, error) {
		attempts++
		if attempts == 1 {
			return nil, firstFailure
		}
		return []upstreamImageResult{{Bytes: []byte{byte(attempts)}}}, nil
	})
	if attempts != 3 || len(items) != 2 || items[0].Bytes[0] != 2 || items[1].Bytes[0] != 3 || !errors.Is(err, firstFailure) {
		t.Fatalf("collected images: attempts=%d items=%v err=%v", attempts, items, err)
	}
}

func TestCollectImageTaskGenerationsHandlesEmptyAndCancellation(t *testing.T) {
	attempts := 0
	items, err := collectImageTaskGenerations(context.Background(), 2, 1, func(ctx context.Context) ([]upstreamImageResult, error) {
		attempts++
		if attempts == 1 {
			return nil, nil
		}
		return []upstreamImageResult{{Bytes: []byte("image")}}, nil
	})
	if attempts != 2 || len(items) != 1 || !errors.Is(err, errNoImageGenerated) {
		t.Fatalf("empty slot: attempts=%d items=%v err=%v", attempts, items, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	attempts = 0
	items, err = collectImageTaskGenerations(ctx, 3, 1, func(context.Context) ([]upstreamImageResult, error) {
		attempts++
		cancel()
		return nil, errors.New("interrupted")
	})
	if attempts != 1 || len(items) != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled generation: attempts=%d items=%v err=%v", attempts, items, err)
	}
}
