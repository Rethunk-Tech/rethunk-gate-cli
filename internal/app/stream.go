package app

import (
	"bytes"
	"io"
	"sync"
)

// ciEnv reports whether the environment says this is CI: CI set and not
// "false" or "0", or GITHUB_ACTIONS=true.
func ciEnv(getenv func(string) string) bool {
	if getenv("GITHUB_ACTIONS") == "true" {
		return true
	}
	return envOn(getenv, "CI")
}

// envOn reports whether an on/off environment switch is on: empty, "0" and
// "false" all mean off, so exporting a switch as 0 never turns a feature off.
func envOn(getenv func(string) string, name string) bool {
	v := getenv(name)
	return v != "" && v != "0" && v != "false"
}

// resolveStream decides whether output streams live. --no-stream beats
// --stream beats the CI default, and the machine shapes (--json, --ndjson)
// never stream: their stdout carries one document.
func resolveStream(force, off, machine bool, getenv func(string) string) bool {
	switch {
	case machine, off:
		return false
	case force:
		return true
	}
	return ciEnv(getenv)
}

// lockedWriter serialises writes to gate's stdout so two gates never
// interleave within a line. Every Write is one whole line (or capped chunk).
//
// A write that fails is dropped from then on. gate's stdout is a display, not
// the log: a reader that closed its end -- `| head -1` -- must not take the
// run down with it, because the log is still being written and the command's
// verdict is still the point. The first failure is remembered so later lines
// cost nothing rather than one failed syscall each.
type lockedWriter struct {
	mu  sync.Mutex
	w   io.Writer
	err error
}

func (l *lockedWriter) writeLine(p []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return
	}
	if _, err := l.w.Write(p); err != nil {
		l.err = err
	}
}

// prefixWriter prints each line a gate writes, prefixed, as it arrives. It
// sits beside the log in the MultiWriter; its Write never returns an error,
// so a failing stdout cannot abort the copy feeding the log.
type prefixWriter struct {
	out     *lockedWriter
	prefix  string
	partial bytes.Buffer
	line    []byte
	// chunked: the line so far was cut at maxTrackedLine, so a remainder that
	// is only the CR of a CRLF is not a line of its own.
	chunked bool
}

func newPrefixWriter(out *lockedWriter, name string) *prefixWriter {
	return &prefixWriter{out: out, prefix: "[" + name + "] "}
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			p.add(b)
			break
		}
		p.add(b[:i])
		p.flush()
		b = b[i+1:]
	}
	return n, nil
}

// add buffers up to maxTrackedLine, emitting a prefixed chunk when full.
func (p *prefixWriter) add(b []byte) {
	for len(b) > 0 {
		room := maxTrackedLine - p.partial.Len()
		if room <= 0 {
			p.flush()
			p.chunked = true
			continue
		}
		take := min(room, len(b))
		p.partial.Write(b[:take])
		b = b[take:]
		if p.partial.Len() >= maxTrackedLine && len(b) > 0 {
			p.flush()
			p.chunked = true
		}
	}
}

func (p *prefixWriter) flush() {
	line := bytes.TrimRight(p.partial.Bytes(), "\r")
	continued := p.chunked
	p.chunked = false
	if continued && len(line) == 0 {
		p.partial.Reset()
		return
	}
	p.line = append(p.line[:0], p.prefix...)
	p.line = append(p.line, line...)
	p.line = append(p.line, '\n')
	p.out.writeLine(p.line)
	p.partial.Reset()
}

// close flushes a trailing partial line.
func (p *prefixWriter) close() {
	if p.partial.Len() > 0 {
		p.flush()
	}
}
