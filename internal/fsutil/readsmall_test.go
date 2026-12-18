package fsutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"
)

func TestReadSmallRefusesOversizeAndNonRegular(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	small := filepath.Join(dir, "small")
	qt.Assert(t, qt.IsNil(os.WriteFile(small, []byte("ok"), 0o600)))
	data, err := ReadSmall(small)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(data), "ok"))

	exact := filepath.Join(dir, "exact")
	f, err := os.Create(exact) //nolint:gosec // test-created temp path
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(f.Truncate(MaxFileBytes)))
	qt.Assert(t, qt.IsNil(f.Close()))
	data, err = ReadSmall(exact)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(len(data), int(MaxFileBytes)))

	big := filepath.Join(dir, "big")
	f, err = os.Create(big) //nolint:gosec // test-created temp path
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(f.Truncate(MaxFileBytes+1)))
	qt.Assert(t, qt.IsNil(f.Close()))
	_, err = ReadSmall(big)
	qt.Check(t, qt.ErrorIs(err, errNotSmallRegular))

	_, err = ReadSmall(dir)
	qt.Check(t, qt.ErrorIs(err, errNotSmallRegular))
}
