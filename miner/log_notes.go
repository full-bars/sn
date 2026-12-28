// Plain notes on known log lines. A raw line is never changed or dropped: the
// first time a known error appears, a short note in parentheses is appended to
// it. Later ones are only counted, and the counts are totaled now and then.
// Unknown errors pass through.
package miner

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
)

const logNotesSummaryInterval = 10 * time.Minute

// knownLogErrors is the one table of errors that get a note. A note says only
// what the error itself shows.
var knownLogErrors = []struct{ match, short, note string }{
	{
		match: "failed to negotiate security protocol: EOF",
		short: "hung up during setup",
		note:  "the other node hung up during setup",
	},
	{
		match: "dial refused because of black hole",
		short: "dial paused after repeated failures",
		note:  "dials of this kind to other nodes kept failing, so this one was skipped; some are still tried",
	},
	{
		match: "gater disallows connection to peer",
		short: "blocked by our filter",
		note:  "skipped, blocked by our own node filter",
	},
	{
		match: "extender leaf is not signed by the record key",
		short: "certificate did not match the listing",
		note:  "rejected a node whose certificate did not match its listing",
	},
	{
		match: "sn_custody_present",
		short: "slot already has its own identity",
		note:  "this slot already has a miner identity of its own, so the older saved login was not imported over it",
	},
}

type logNotes struct {
	mu        sync.Mutex
	explained []bool
	// occurrences since the last total
	counts []int
}

func newLogNotes() *logNotes {
	return &logNotes{explained: make([]bool, len(knownLogErrors)), counts: make([]int, len(knownLogErrors))}
}

// annotate returns message with a note on each line that shows a known error
// for the first time. One message can hold several lines, one per address.
func (self *logNotes) annotate(message string) string {
	lines := strings.Split(message, "\n")
	self.mu.Lock()
	defer self.mu.Unlock()
	for i, line := range lines {
		for k, known := range knownLogErrors {
			if !strings.Contains(line, known.match) {
				continue
			}
			self.counts[k]++
			if !self.explained[k] {
				self.explained[k] = true
				lines[i] = line + " (" + known.note + ")"
			}
			break
		}
	}
	return strings.Join(lines, "\n")
}

// total is the line that counts the known errors since the last call, "" when
// there were none.
func (self *logNotes) total() string {
	self.mu.Lock()
	defer self.mu.Unlock()
	parts := []string{}
	for k, n := range self.counts {
		if 0 < n {
			parts = append(parts, fmt.Sprintf("%dx %s", n, knownLogErrors[k].short))
			self.counts[k] = 0
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "[notes] known errors since the last total: " + strings.Join(parts, ", ")
}

func (self *logNotes) run(ctx context.Context) {
	ticker := time.NewTicker(logNotesSummaryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if line := self.total(); line != "" {
			tlog("%s\n", line)
		}
	}
}

// minerLogNotes annotates the miner's own lines and connect's. It is nil until
// the long-running provider starts, so one-shot commands print as before.
var minerLogNotes *logNotes

func startLogNotes() {
	minerLogNotes = newLogNotes()
	connect.SetDefaultLogger(notingLogger{notes: minerLogNotes, verbose: connect.NewGlogLogger()})
	go minerLogNotes.run(context.Background())
}

// notingLogger is connect's glog logger with the notes added. The depth keeps
// the logged file and line at the caller.
type notingLogger struct {
	notes   *logNotes
	verbose connect.Logger
}

func (self notingLogger) Info(args ...any) {
	glog.InfoDepth(1, self.notes.annotate(fmt.Sprint(args...)))
}

func (self notingLogger) Infof(format string, args ...any) {
	glog.InfoDepth(1, self.notes.annotate(fmt.Sprintf(format, args...)))
}

func (self notingLogger) Warningf(format string, args ...any) {
	glog.WarningDepth(1, self.notes.annotate(fmt.Sprintf(format, args...)))
}

func (self notingLogger) Errorf(format string, args ...any) {
	glog.ErrorDepth(1, self.notes.annotate(fmt.Sprintf(format, args...)))
}

// Verbose lines are for diagnosis and stay raw.
func (self notingLogger) V(level int32) connect.Verbose {
	return self.verbose.V(level)
}
