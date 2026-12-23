package app

import (
	"context"
	"errors"
	"time"
)

const (
	defaultImageResultSeconds    = 300
	defaultImageBatchConcurrency = 3
)

func imageResultSeconds(seconds int) int {
	if seconds < 1 {
		return defaultImageResultSeconds
	}
	return min(seconds, 86400)
}

func imageBatchLimit(n int) int {
	if n < 1 {
		return defaultImageBatchConcurrency
	}
	return min(n, 4)
}

func (s *Server) imageBatchConcurrency() int {
	s.imageSettingsMu.RLock()
	defer s.imageSettingsMu.RUnlock()
	return imageBatchLimit(s.cfg.ImageBatchConcurrency)
}

type imageQueueBudgetKey struct{}

// Each output owns one sequential sequence of account and proxy waits.
// Generation time does not consume the optional smaller queue allowance.
type imageQueueBudget struct{ remaining time.Duration }

var errImageResultDeadline = &imageTimeoutError{
	code: "image_result_timeout", message: "单张生图总超时，请稍后重试", cause: context.DeadlineExceeded,
}

func withImageBudget(ctx context.Context, totalSeconds, queueSeconds int) (context.Context, context.CancelFunc) {
	if queueSeconds > 0 {
		ctx = context.WithValue(ctx, imageQueueBudgetKey{}, &imageQueueBudget{time.Duration(queueSeconds) * time.Second})
	}
	return context.WithTimeoutCause(ctx, time.Duration(imageResultSeconds(totalSeconds))*time.Second, errImageResultDeadline)
}

func imageWaitContext(ctx context.Context, metric string) (context.Context, func()) {
	end := imageStage(ctx, metric)
	budget, _ := ctx.Value(imageQueueBudgetKey{}).(*imageQueueBudget)
	if budget == nil {
		return ctx, end
	}
	start := time.Now()
	wait, cancel := context.WithTimeout(ctx, budget.remaining)
	return wait, func() {
		cancel()
		budget.remaining -= time.Since(start)
		end()
	}
}

func imageBudgetError(ctx context.Context, err error) error {
	if !errors.Is(context.Cause(ctx), errImageResultDeadline) {
		return err
	}
	var phase *imagePhaseError
	if errors.As(err, &phase) {
		return imageFailureAt(phase.phase, phase.step, errImageResultDeadline)
	}
	return errImageResultDeadline
}
