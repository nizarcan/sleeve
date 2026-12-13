package worker

import (
	"context"
	"sync/atomic"
	"testing"
)

func TestForEach(t *testing.T) {
	t.Parallel()
	items := []int{1, 2, 3, 4, 5}
	var sum atomic.Int64
	ForEach(context.Background(), 3, items, func(v int) {
		sum.Add(int64(v))
	})
	if sum.Load() != 15 {
		t.Fatalf("sum = %d, want 15", sum.Load())
	}
}

func TestForEachCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var ran atomic.Int64
	ForEach(ctx, 2, []int{1, 2, 3, 4, 5}, func(int) {
		ran.Add(1)
	})
	if ran.Load() > 2 {
		t.Fatalf("ran = %d items after cancel", ran.Load())
	}
}

func TestMap(t *testing.T) {
	t.Parallel()
	ch := Map(context.Background(), 4, []int{1, 2, 3, 4}, func(v int) int { return v * 10 })
	total := 0
	for v := range ch {
		total += v
	}
	if total != 100 {
		t.Fatalf("total = %d, want 100", total)
	}
}
