package progress

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestProgress(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	c := StartWith("lyrics", 4, func() string { return "synced=1" }, Options{
		Interval: 20 * time.Millisecond,
		Logger:   logger,
	})
	c.Add()
	time.Sleep(50 * time.Millisecond)
	c.Stop()
	out := buf.String()
	for _, want := range []string{"lyrics progress", "done=1", "total=4", "pct=25", "eta=", `counts="synced=1"`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
}
