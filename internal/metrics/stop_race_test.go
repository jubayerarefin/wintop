package metrics

import (
	"sync"
	"testing"
	"time"
)

// TestConcurrentStop exercises the UI-quit and main-defer double-stop path:
// calling Stop concurrently (and again after close) must never panic with
// "close of closed channel".
func TestConcurrentStop(t *testing.T) {
	c := NewCollector(30)
	c.Start(50 * time.Millisecond)
	time.Sleep(120 * time.Millisecond)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Stop()
		}()
	}
	wg.Wait()
	// Sequential extra call after everything closed must also be safe.
	c.Stop()
}
