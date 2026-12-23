package budget

import (
	"fmt"
	"strings"
)

// DefaultMaxBytes caps tool output so AI contexts never drown in raw dumps.
const DefaultMaxBytes = 4000

// Writer accumulates compact lines while strictly honoring a byte budget.
type Writer struct {
	buf       strings.Builder
	maxBytes  int
	truncated bool
	omitted   int
}

// New creates a budgeted writer. A non-positive limit falls back to DefaultMaxBytes.
func New(maxBytes int) *Writer {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	return &Writer{
		buf:       strings.Builder{},
		maxBytes:  maxBytes,
		truncated: false,
		omitted:   0,
	}
}

// reserve is the space kept free for the truncation footer.
func (w *Writer) reserve() int {
	if w.maxBytes < 128 {
		return 16
	}
	return 64
}

// Line appends a single line if within budget. Returns false once truncated.
func (w *Writer) Line(s string) bool {
	if w.truncated {
		w.omitted++
		return false
	}
	need := len(s) + 1
	if w.buf.Len()+need > w.maxBytes-w.reserve() {
		w.truncated = true
		w.omitted++
		return false
	}
	w.buf.WriteString(s)
	w.buf.WriteByte('\n')
	return true
}

// Linef formats and appends a line within budget.
func (w *Writer) Linef(format string, args ...any) bool {
	return w.Line(fmt.Sprintf(format, args...))
}

// Skip records additional omitted lines when a caller stops early after truncation.
func (w *Writer) Skip(n int) {
	if n > 0 {
		w.truncated = true
		w.omitted += n
	}
}

// Truncated reports whether any lines were omitted due to budget.
func (w *Writer) Truncated() bool {
	return w.truncated
}

// String renders the final compact output, strictly bounded to maxBytes.
func (w *Writer) String() string {
	if !w.truncated {
		s := w.buf.String()
		if len(s) > w.maxBytes {
			return s[:w.maxBytes]
		}
		return s
	}

	footer := fmt.Sprintf("... [truncated: +%d lines omitted; raise -budget]\n", w.omitted)
	if len(footer) >= w.maxBytes {
		short := "... [truncated]\n"
		if len(short) > w.maxBytes {
			return short[:w.maxBytes]
		}
		return short
	}

	body := w.buf.String()
	maxBody := w.maxBytes - len(footer)
	if len(body) > maxBody {
		body = body[:maxBody]
		if idx := strings.LastIndexByte(body, '\n'); idx >= 0 {
			body = body[:idx+1]
		}
	}
	return body + footer
}
