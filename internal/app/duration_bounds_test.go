package app

import (
	"testing"

	durationresult "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

func TestDurationHistorySupportsTimeoutPercentile(t *testing.T) {
	if durationresult.MaxSamples < minTimeoutSamples {
		t.Fatalf("duration history cap %d is below timeout sample minimum %d", durationresult.MaxSamples, minTimeoutSamples)
	}
}
