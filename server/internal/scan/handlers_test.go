package scan

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestCompletionNotifierFiresOnce simulates the streaming branch and the
// client-gone drain branch both observing Done for the same scan.
func TestCompletionNotifierFiresOnce(t *testing.T) {
	h := &Handlers{}
	var calls atomic.Int32
	fired := make(chan struct{}, 4)
	h.SetOnScanComplete(func(*ScanJob) {
		calls.Add(1)
		fired <- struct{}{}
	})

	notify := h.completionNotifier()
	job := &ScanJob{ID: "scan-1"}
	notify(job) // streaming branch
	notify(job) // drain branch

	select {
	case <-fired:
	case <-time.After(time.Second):
		t.Fatal("completion callback never fired")
	}
	time.Sleep(100 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("callback fired %d times, want 1", n)
	}
}

func TestCompletionNotifierNilJobDoesNotConsume(t *testing.T) {
	h := &Handlers{}
	fired := make(chan string, 2)
	h.SetOnScanComplete(func(j *ScanJob) { fired <- j.ID })
	notify := h.completionNotifier()
	notify(nil)
	notify(&ScanJob{ID: "scan-2"})
	select {
	case id := <-fired:
		if id != "scan-2" {
			t.Fatalf("got %q", id)
		}
	case <-time.After(time.Second):
		t.Fatal("callback not fired after nil job")
	}
}

func TestCompletionNotifierWithoutCallback(t *testing.T) {
	h := &Handlers{}
	h.SetOnScanComplete(nil)
	h.completionNotifier()(&ScanJob{ID: "scan-3"}) // must not panic
}
