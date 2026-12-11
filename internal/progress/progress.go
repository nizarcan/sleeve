package progress

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Interval between progress lines; a run shorter than this logs nothing.
var Interval = 30 * time.Second

type Counter struct {
	name    string
	total   int
	start   time.Time
	done    atomic.Int64
	summary func() string
	stop    chan struct{}
	wg      sync.WaitGroup
}

// Start logs "<name> progress" every Interval until Stop. summary, if set,
// adds the step's running counts.
func Start(name string, total int, summary func() string) *Counter {
	c := &Counter{name: name, total: total, start: time.Now(), summary: summary, stop: make(chan struct{})}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		t := time.NewTicker(Interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				c.log()
			case <-c.stop:
				return
			}
		}
	}()
	return c
}

func (c *Counter) Add() { c.done.Add(1) }

func (c *Counter) Stop() {
	close(c.stop)
	c.wg.Wait()
}

func (c *Counter) log() {
	done := int(c.done.Load())
	attrs := []any{"done", done, "total", c.total}
	if c.total > 0 {
		attrs = append(attrs, "pct", done*100/c.total)
	}
	if elapsed := time.Since(c.start); done > 0 && c.total > done {
		eta := time.Duration(float64(elapsed) / float64(done) * float64(c.total-done))
		attrs = append(attrs, "eta", eta.Round(time.Second))
	}
	if c.summary != nil {
		attrs = append(attrs, "counts", c.summary())
	}
	slog.Info(c.name+" progress", attrs...)
}
