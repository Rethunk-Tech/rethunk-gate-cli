package app

import (
	"bytes"
	"time"
)

// maxTrackedLine bounds how much of a single line the tracker keeps in
// memory. Minified bundles and base64 blobs arrive as one enormous line, and
// a tracker that grew to hold them would defeat the point of not buffering
// the output. The log still receives every byte -- this cap governs only what
// gate can quote back.
const maxTrackedLine = 8 << 10

// maxMarks is how many failure-marker lines a failure quotes above its tail.
const maxMarks = 3

// logLine is one line of output and its number in the log.
type logLine struct {
	n    int
	text string
}

// isFailureMarker reports a line that test runners and linters head a failure
// with. It picks lines to show and has no say in any verdict.
func isFailureMarker(line []byte) bool {
	trimmed := bytes.TrimLeft(line, " \t")
	return bytes.HasPrefix(line, []byte("(fail)")) || // bun
		bytes.HasPrefix(line, []byte("E ")) || // pytest
		bytes.HasPrefix(line, []byte("error")) ||
		bytes.HasPrefix(trimmed, []byte("FAIL")) ||
		bytes.HasPrefix(trimmed, []byte("--- FAIL")) || // Go
		bytes.HasPrefix(trimmed, []byte("×")) || // Biome
		bytes.Contains(line, []byte("panicked")) // Rust
}

// lineTracker watches a byte stream going past on its way to the log and
// keeps a bounded summary of it: the last tailN lines, the first failure
// markers, and when and what it last said.
//
// It is an io.Writer so it can sit in a MultiWriter beside the log file.
// Whatever it decides to keep, the log has already received in full: the
// tracker never sits between the command and the log, only alongside it.
type lineTracker struct {
	tailN int

	partial bytes.Buffer

	// ring holds the last tailN lines seen in reused buffers, so a line on
	// its way past costs a copy and no allocation; next is the oldest one
	// once the ring is full.
	ring [][]byte
	next int

	// saw records that the command wrote something, which an empty tail does
	// not: with --tail 0 the tracker keeps nothing, and "no output" would be
	// a false statement about a log that has plenty.
	saw bool

	// lines counts finished lines; marks are the first maxMarks of them that
	// head a failure.
	lines int
	marks []logLine

	// cutoff is the gate's time limit. Output from then on is the command
	// reacting to being stopped, so lastAt and last stop moving.
	cutoff time.Time
	frozen bool
	lastAt time.Time
	last   []byte
}

func newLineTracker(tailN int) *lineTracker {
	return &lineTracker{tailN: tailN}
}

// Write never reports an error: a tracker that failed would abort the
// io.Copy feeding the log, turning a summarising convenience into a reason
// the complete log is missing.
func (t *lineTracker) Write(p []byte) (int, error) {
	n := len(p)
	if n > 0 {
		t.saw = true
		switch now := time.Now(); {
		case t.cutoff.IsZero() || now.Before(t.cutoff):
			t.lastAt = now
		case !t.frozen:
			t.keepLast(t.partial.Bytes())
			t.frozen = true
		}
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			t.appendPartial(p)
			break
		}
		t.appendPartial(p[:i])
		t.finishLine()
		p = p[i+1:]
	}
	return n, nil
}

// appendPartial adds to the line being assembled, stopping at the cap. The
// bytes beyond it are dropped from the tracker alone.
func (t *lineTracker) appendPartial(p []byte) {
	if room := maxTrackedLine - t.partial.Len(); room > 0 {
		if len(p) > room {
			p = p[:room]
		}
		t.partial.Write(p)
	}
}

func (t *lineTracker) finishLine() {
	line := bytes.TrimRight(t.partial.Bytes(), "\r")
	t.lines++
	if len(t.marks) < maxMarks && isFailureMarker(line) {
		t.marks = append(t.marks, logLine{t.lines, string(line)})
	}
	if !t.frozen {
		t.keepLast(line)
	}
	switch {
	case t.tailN <= 0:
	case len(t.ring) < t.tailN:
		t.ring = append(t.ring, bytes.Clone(line))
	default:
		t.ring[t.next] = append(t.ring[t.next][:0], line...)
		t.next = (t.next + 1) % len(t.ring)
	}
	t.partial.Reset()
}

// keepLast remembers line as the last one said, unless it is blank.
func (t *lineTracker) keepLast(line []byte) {
	if len(bytes.TrimSpace(line)) > 0 {
		t.last = append(t.last[:0], line...)
	}
}

// marksAbove is the failure markers the tail does not reach.
func (t *lineTracker) marksAbove() []logLine {
	first := t.lines - len(t.ring)
	for i, m := range t.marks {
		if m.n > first {
			return t.marks[:i]
		}
	}
	return t.marks
}

// tail is the last tailN lines seen, oldest first.
func (t *lineTracker) tail() []string {
	if len(t.ring) == 0 {
		return nil
	}
	out := make([]string, 0, len(t.ring))
	for i := range t.ring {
		out = append(out, string(t.ring[(t.next+i)%len(t.ring)]))
	}
	return out
}

// pending reports whether the stream ended mid-line. Callers appending to the
// log need it to know whether their own line would land on the end of the
// command's last one.
func (t *lineTracker) pending() bool { return t.partial.Len() > 0 }

// close finalises a stream that ended without a trailing newline, so the last
// line of output is not lost from the summary.
func (t *lineTracker) close() {
	if t.partial.Len() > 0 {
		t.finishLine()
	}
}
