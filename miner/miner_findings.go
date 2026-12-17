package miner

// What the running miner finds wrong with how it runs here, each with the fix
// its operator applies. A finding goes three ways: once into the log as a
// framed block a person reading `docker logs` or `journalctl` can't miss, as
// a diagnostics record (urnetwork-provider-diagnostics-v1) for programs, and
// into the status file, where `provider status` shows it until it no longer
// holds. `provider doctor` makes the same checks itself, so it answers with
// the miner stopped too.

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

// The closed codes of a finding.
const (
	// none of the DNS over HTTPS servers clients resolve names with through
	// the direct slot answers from its network (exit_dns.go)
	minerFindingExitDnsBlocked = "exit_dns_blocked"
)

// One thing the miner found wrong. Title is a line for a status row; Summary
// says what and why it matters, in sentences; Fix is the commands or steps,
// one per line. None holds a credential or an identity.
type minerFinding struct {
	Code    string    `json:"code"`
	Title   string    `json:"title"`
	Summary string    `json:"summary"`
	Fix     string    `json:"fix,omitempty"`
	FoundAt time.Time `json:"found_at"`
}

// The finding as one guidance text: the title as its first sentence, the
// summary, then "Fix: " and the fix's lines, a command ended by "; ".
func (self minerFinding) guidance() string {
	var text strings.Builder
	text.WriteString(self.Title + ". " + self.Summary)
	if self.Fix == "" {
		return text.String()
	}
	text.WriteString(" Fix:")
	for _, line := range strings.Split(self.Fix, "\n") {
		text.WriteString(" " + line)
		if !strings.HasSuffix(line, ".") && !strings.HasSuffix(line, ":") {
			text.WriteString(";")
		}
	}
	return strings.TrimSuffix(text.String(), ";")
}

// The current findings of one run, by code, for the status file. Safe for
// concurrent use.
type minerFindings struct {
	stateLock sync.Mutex
	byCode    map[string]minerFinding
}

func newMinerFindings() *minerFindings {
	return &minerFindings{byCode: map[string]minerFinding{}}
}

// Records finding in place of an earlier one with its code.
func (self *minerFindings) set(finding minerFinding) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.byCode[finding.Code] = finding
}

// Removes the finding with code, once it no longer holds.
func (self *minerFindings) clear(code string) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.byCode, code)
}

// The findings in code order, nil for none.
func (self *minerFindings) current() []minerFinding {
	if self == nil {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.byCode) == 0 {
		return nil
	}
	findings := make([]minerFinding, 0, len(self.byCode))
	for _, finding := range self.byCode {
		findings = append(findings, finding)
	}
	slices.SortFunc(findings, func(a minerFinding, b minerFinding) int {
		return strings.Compare(a.Code, b.Code)
	})
	return findings
}

// Writes finding to a log as a framed block: a rule, the title, the summary,
// the fix indented under "Fix:", and a rule, every line marked "provider:" so
// a search of a shared log finds it.
func writeMinerFindingBlock(w io.Writer, finding minerFinding) {
	if w == nil {
		return
	}
	var block strings.Builder
	rule := "provider: " + strings.Repeat("!", 72) + "\n"
	block.WriteString(rule)
	fmt.Fprintf(&block, "provider: ! %s.\n", finding.Title)
	fmt.Fprintf(&block, "provider: ! %s\n", finding.Summary)
	if finding.Fix != "" {
		block.WriteString("provider: ! Fix:\n")
		for _, line := range strings.Split(finding.Fix, "\n") {
			fmt.Fprintf(&block, "provider: !   %s\n", line)
		}
	}
	block.WriteString(rule)
	// one write, so the block isn't interleaved with other lines
	_, _ = io.WriteString(w, block.String())
}
