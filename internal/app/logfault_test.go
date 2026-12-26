package app

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"
)

type faultyLog struct {
	*os.File
	failTrailer, failClose bool
	closed                 bool
}

func (f *faultyLog) Write(p []byte) (int, error) {
	if f.failTrailer && strings.Contains(string(p), trailerPrefix) {
		return 0, errors.New("trailer refused")
	}
	return f.File.Write(p)
}

func (f *faultyLog) Close() error {
	f.closed = true
	err := f.File.Close()
	if f.failClose {
		return errors.New("close refused")
	}
	return err
}

// Not parallel: it swaps package seams. A log that fails only at the trailer
// or only at Close is reported and never changes the command's status, and a
// pipe that cannot be made still finishes the opened log.
func TestLogAndPipeFaultsAreReported(t *testing.T) {
	origWrap, origPipe := wrapLog, makePipe
	t.Cleanup(func() { wrapLog, makePipe = origWrap, origPipe })
	spec := func() gateSpec { return gateSpec{argv: []string{"sh", "-c", "exit 3"}, dir: t.TempDir()} }

	for name, f := range map[string]*faultyLog{
		"trailer": {failTrailer: true},
		"close":   {failClose: true},
	} {
		wrapLog = func(file *os.File) io.WriteCloser { f.File = file; return f }
		res := runOne(testCtx(t), spec(), options{logPath: tempLog(t)})
		qt.Check(t, qt.Equals(res.code, Code(3)), qt.Commentf(name))
		qt.Check(t, qt.ErrorMatches(res.fatalErr, ".*may be incomplete.*"), qt.Commentf(name))
	}

	for name, f := range map[string]*faultyLog{
		"clean":   {},
		"trailer": {failTrailer: true},
		"close":   {failClose: true},
	} {
		wrapLog = func(file *os.File) io.WriteCloser { f.File = file; return f }
		makePipe = func() (*os.File, *os.File, error) { return nil, nil, errors.New("no fds") }
		log := tempLog(t)
		res := runOne(testCtx(t), spec(), options{logPath: log})
		qt.Check(t, qt.ErrorMatches(res.fatalErr, ".*cannot make a pipe.*"), qt.Commentf(name))
		if name != "clean" {
			qt.Check(t, qt.ErrorMatches(res.fatalErr, ".*cannot make a pipe.*may be incomplete.*"), qt.Commentf(name))
		}
		qt.Check(t, qt.IsTrue(f.closed), qt.Commentf(name))
		b, err := os.ReadFile(log)
		qt.Assert(t, qt.IsNil(err))
		if !f.failTrailer {
			qt.Check(t, qt.StringContains(string(b), trailerPrefix), qt.Commentf(name))
		}
	}
}

// allow-failure excuses the command's verdict, never a lost log.
func TestLostLogFailsAnExcusedGate(t *testing.T) {
	t.Parallel()
	res := gateResult{
		spec: gateSpec{role: "x", allowFailure: true}, started: true, code: Code(3),
		tracker: newLineTracker(0), fatalErr: errors.New("log may be incomplete"),
	}
	qt.Check(t, qt.Equals(report([]gateResult{res}, options{quiet: true}, io.Discard, io.Discard), Fatal))
}
