// Package worker provides bounded concurrent fan-out helpers.
package worker

import (
	"context"
	"sync"
)

// ForEach runs fn over items using up to workers goroutines. It stops
// dispatching new items once ctx is canceled and waits for active workers
// to finish before returning.
func ForEach[T any](ctx context.Context, workers int, items []T, fn func(T)) {
	if len(items) == 0 {
		return
	}
	n := min(max(workers, 1), len(items))
	jobs := make(chan T)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range jobs {
				fn(it)
			}
		}()
	}
feed:
	for _, it := range items {
		select {
		case jobs <- it:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
}

// Map runs fn over items using up to workers goroutines and streams results on
// the returned channel, closing it once all dispatched work completes.
func Map[In, Out any](ctx context.Context, workers int, items []In, fn func(In) Out) <-chan Out {
	results := make(chan Out)
	if len(items) == 0 {
		close(results)
		return results
	}
	n := min(max(workers, 1), len(items))
	jobs := make(chan In)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range jobs {
				results <- fn(it)
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, it := range items {
			select {
			case jobs <- it:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()
	return results
}
