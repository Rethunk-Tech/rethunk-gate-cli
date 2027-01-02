package testutil

import (
	"syscall"
	"testing"
	"time"
)

// A fixture is written while another goroutine may be forking; the write must
// not open the file until that fork is over, or the caller's exec can hit ETXTBSY.
func TestWriteWaitsForAForkInFlight(t *testing.T) {
	syscall.ForkLock.Lock()
	done := make(chan struct{})
	go func() {
		Write(t, t.TempDir(), "f", "x")
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("Write returned while a fork was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	syscall.ForkLock.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Write did not return after the fork finished")
	}
}
