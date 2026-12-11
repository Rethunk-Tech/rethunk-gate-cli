package app

import (
	"sync"
	"testing"
)

// testOrphanScans names the tests whose runs scan /proc for leftover processes.
var testOrphanScans sync.Map // test name -> struct{}

// setOrphanScan turns the /proc scans on for t's runs; they are off otherwise.
func setOrphanScan(t *testing.T) {
	t.Helper()
	testOrphanScans.Store(t.Name(), struct{}{})
	t.Cleanup(func() { testOrphanScans.Delete(t.Name()) })
}
