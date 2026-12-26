// Package diag keeps the last events and log lines for the diagnostics file.
// It stores them as they are and hides private data only on export (Redact),
// so one place decides what is private.
package diag

import (
	"bytes"
	"sync"
	"time"
)

const (
	maxEvents   = 5000 // a whole relay capture (#18)
	maxLogLines = 1000
	maxText     = 4096 // longer strings in events are cut
)

// Event is one thing a camera did: an HTTP request, a first TCP packet, an MQTT packet
type Event struct {
	Time time.Time `json:"time"`
	Kind string    `json:"kind"`
	Addr string    `json:"addr"`
	Data any       `json:"data"`
}

// Recorder is safe for use from many goroutines. It is also an io.Writer for log lines.
type Recorder struct {
	mu     sync.Mutex
	events []Event
	logs   []string
	part   []byte // a log line without its newline yet
}

func New() *Recorder { return &Recorder{} }

func (r *Recorder) Add(kind, addr string, data any) {
	r.mu.Lock()
	r.events = appendRing(r.events, Event{Time: time.Now(), Kind: kind, Addr: addr, Data: data}, maxEvents)
	r.mu.Unlock()
}

// Write takes log output and keeps whole lines
func (r *Recorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.part = append(r.part, p...)
	for {
		i := bytes.IndexByte(r.part, '\n')
		if i < 0 {
			break
		}
		r.logs = appendRing(r.logs, string(r.part[:i]), maxLogLines)
		r.part = r.part[i+1:]
	}
	if len(r.part) > maxText {
		r.part = r.part[:0]
	}
	return len(p), nil
}

// Snapshot returns copies of the events and log lines, oldest first, not redacted
func (r *Recorder) Snapshot() ([]Event, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event{}, r.events...), append([]string{}, r.logs...)
}

func appendRing[T any](s []T, v T, max int) []T {
	if len(s) >= max {
		s = append(s[:0], s[len(s)-max+1:]...)
	}
	return append(s, v)
}

// Text makes a string of b for an event: as is when it is text, else hex. Long ones are cut.
func Text(b []byte) string {
	cut := ""
	if len(b) > maxText {
		b, cut = b[:maxText], "…(cut)"
	}
	for _, c := range b {
		if c < 0x20 && c != '\n' && c != '\r' && c != '\t' || c == 0x7f {
			return "hex:" + hexString(b) + cut
		}
	}
	if !utf8Valid(b) {
		return "hex:" + hexString(b) + cut
	}
	return string(b) + cut
}
