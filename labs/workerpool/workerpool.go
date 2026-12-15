// Package workerpool реализует пул воркеров с ограничением параллелизма.
package workerpool

import (
	"context"
	"errors"
	"sync"
)

// ErrInvalidLimit возвращается при передаче неположительного лимита воркеров.
var ErrInvalidLimit = errors.New("workerpool: n must be positive")

// Run выполняет переданные задачи jobs, ограничивая число одновременно работающих до n.
// Если n <= 0, возвращает ErrInvalidLimit.
// Если ctx отменяется, новые задачи не запускаются. Ошибки задач объединяются через errors.Join.
// К моменту возврата из Run все запущенные горутины гарантированно завершаются.
func Run(ctx context.Context, n int, jobs []func(context.Context) error) error {
	if n <= 0 {
		return ErrInvalidLimit
	}
	if len(jobs) == 0 {
		return ctx.Err()
	}

	var (
		wg      sync.WaitGroup
		sem     = make(chan struct{}, n)
		errMu   sync.Mutex
		errList []error
	)

loop:
	for _, job := range jobs {
		select {
		case <-ctx.Done():
			errMu.Lock()
			errList = append(errList, ctx.Err())
			errMu.Unlock()
			break loop
		case sem <- struct{}{}:
		}

		// Если контекст отменён одновременно с освобождением слота, select может
		// выбрать любую готовую ветку. Перепроверяем ctx.Err() перед запуском.
		if err := ctx.Err(); err != nil {
			<-sem
			errMu.Lock()
			errList = append(errList, err)
			errMu.Unlock()
			break loop
		}

		wg.Go(func() {
			defer func() {
				<-sem
			}()

			if err := job(ctx); err != nil {
				errMu.Lock()
				errList = append(errList, err)
				errMu.Unlock()
			}
		})
	}

	wg.Wait()
	return errors.Join(errList...)
}
