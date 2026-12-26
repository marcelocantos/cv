// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

// Whatever a runner sends is untrusted bytes headed for this machine's disk
// and someone's terminal. All of it reaches a job's log through this file:
// escaped, and counted against one cap for the job.

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxRunnerMessage bounds a runner's error reply and what is kept of a
// failed connection's output.
const maxRunnerMessage = 4 << 10

// escapeRunnerOutput makes p safe to show: newlines and tabs pass, other
// control characters and bytes that are not UTF-8 are written out as \x1b
// and the like. used is how much of p was taken; unless final, a character
// cut off at the end of p is left to be read again.
func escapeRunnerOutput(p []byte, final bool) (out []byte, used int) {
	out = make([]byte, 0, len(p))
	for used < len(p) {
		r, size := utf8.DecodeRune(p[used:])
		switch {
		case !final && !utf8.FullRune(p[used:]):
			return out, used
		case r == '\r':
			if used+1 == len(p) && !final {
				return out, used
			}
			if used+1 == len(p) || p[used+1] != '\n' {
				out = append(out, '\n')
			}
		case r == '\n' || r == '\t':
			out = append(out, byte(r))
		case r == utf8.RuneError && size == 1:
			out = fmt.Appendf(out, `\x%02x`, p[used])
		case r < 0x80 && unicode.IsControl(r):
			out = fmt.Appendf(out, `\x%02x`, r)
		case unicode.IsControl(r):
			out = fmt.Appendf(out, `\u%04x`, r)
		default:
			out = append(out, p[used:used+size]...)
		}
		used += size
	}
	return out, used
}

// keep writes already escaped text to the job's log, up to the job's cap.
func (rec *runnerRecord) keep(w io.Writer, text []byte) error {
	if rec.LogCut {
		return nil
	}
	room := max(0, runnerLogCap-rec.LogBytes)
	cut := int64(len(text)) > room
	if cut {
		for room > 0 && !utf8.RuneStart(text[room]) {
			room--
		}
		text = text[:room]
	}
	n, err := w.Write(text)
	rec.LogBytes += int64(n)
	if err == nil && cut {
		rec.LogCut = true
		_, err = fmt.Fprintf(w, "\ncv: runner output passed %d bytes; further runner output is not kept. The job runs on and its verdict is unaffected.\n", runnerLogCap)
	}
	return err
}

// capture keeps the first maxRunnerMessage bytes written to it.
type capture struct{ buf bytes.Buffer }

func (c *capture) Write(p []byte) (int, error) {
	c.buf.Write(p[:min(len(p), max(0, maxRunnerMessage-c.buf.Len()))])
	return len(p), nil
}

// line is the captured text, safe to show, on one line. wsl.exe reports its
// own errors in UTF-16, so NULs are dropped.
func (c *capture) line() string {
	text, _ := escapeRunnerOutput(bytes.ReplaceAll(c.buf.Bytes(), []byte{0}, nil), true)
	return strings.Join(strings.Fields(string(text)), " ")
}
