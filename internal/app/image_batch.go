package app

import (
	"context"
	"iter"
	"sync"
)

type imageBatchSlot struct {
	index int
	item  upstreamImageResult
	err   error
}

type imageOutputNumberKey struct{}

// Generate concurrently, but keep response writes and saves ordered. Limit
// the window of pending results as well as the number of running jobs.
func imageBatch(parent context.Context, count, limit int, generate func(context.Context) ([]upstreamImageResult, error)) iter.Seq[imageBatchSlot] {
	return func(yield func(imageBatchSlot) bool) {
		parent, finish := withImageRequestState(parent)
		defer finish()
		state := imageRequestFrom(parent)
		ctx, cancel := context.WithCancel(parent)
		var wg sync.WaitGroup
		defer func() {
			cancel()
			wg.Wait()
		}()
		run := func(index int) imageBatchSlot {
			slot := imageBatchSlot{index: index, err: ctx.Err()}
			if slot.err == nil {
				slot.err = state.stopReason()
			}
			if slot.err != nil {
				return slot
			}
			items, err := generate(context.WithValue(ctx, imageOutputNumberKey{}, index+1))
			switch {
			case err != nil:
				stopImageOnDenial(ctx, err)
				slot.err = err
			case len(items) == 0:
				slot.err = errNoImageGenerated
			default:
				slot.item = items[0]
				slot.item.outputNumber = index + 1
			}
			return slot
		}
		limit = min(count, max(1, limit))
		if limit <= 1 {
			for i := range count {
				if !yield(run(i)) || ctx.Err() != nil {
					return
				}
			}
			return
		}
		pending := make([]chan imageBatchSlot, count)
		next := 0
		for i := range count {
			for next < min(count, i+limit) && ctx.Err() == nil {
				index := next
				next++
				done := make(chan imageBatchSlot, 1)
				pending[index] = done
				wg.Go(func() { done <- run(index) })
			}
			if ctx.Err() != nil {
				yield(imageBatchSlot{index: i, err: ctx.Err()})
				return
			}
			if !yield(<-pending[i]) {
				return
			}
		}
	}
}
