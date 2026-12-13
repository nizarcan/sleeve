package progress

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Interval is the default interval between progress lines; a run shorter than
// this logs nothing.
var Interval = 30 * time.Second

type Options struct {
	Interval time.Duration
	Logger   *slog.Logger
}

type Counter struct {
	name    string
	total   int
	start   time.Time
	done    atomic.Int64
	summary func() string
	logger  *slog.Logger
	stop    chan struct{}
	wg      sync.WaitGroup
}

// Start logs "<name> progress" every Interval until Stop. summary, if set,
// adds the step's running counts.
func Start(name string, total int, summary func() string) *Counter {
	return StartWith(name, total, summary, Options{})
}

// StartWith is like Start with explicit interval and logger overrides.
func StartWith(name string, total int, summary func() string, opt Options) *Counter {
	interval := opt.Interval
	if interval <= 0 {
		interval = Interval
	}
	logger := opt.Logger
	if logger == nil {
		logger = slog.Default()
	}
	c := &Counter{
		name:    name,
		total:   total,
		start:   time.Now(),
		summary: summary,
		logger:  logger,
		stop:    make(chan struct{}),
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		t := time.NewTicker(interval)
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
	c.logger.Info(c.name+" progress", attrs...)
}
