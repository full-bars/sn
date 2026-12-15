package urnettools

import (
	"time"

	"github.com/urfoundation/sn/internal/tui"
)

// topNoticeFor is how long a one-line message holds the footer row.
const topNoticeFor = 6 * time.Second

// topNoticeNoClipboard is what c says where there is no terminal to copy from.
const topNoticeNoClipboard = "No clipboard here: top has no terminal to copy the screen from."

// setNotice shows a one-line message in place of the footer hints for a few
// seconds, so a result or a refusal is not lost behind the key line.
func (m *topModel) setNotice(text string) {
	m.notice, m.noticeUntil = text, m.now().Add(topNoticeFor)
}

// noticeActive reports whether a message still holds the footer row.
func (m *topModel) noticeActive() bool {
	return m.notice != "" && m.now().Before(m.noticeUntil)
}

// drawNotice draws the one-line message on the bottom row of b, in place of
// the footer hints.
func (m *topModel) drawNotice(b *tui.Buffer) {
	if !m.noticeActive() || b.Height() == 0 {
		return
	}
	row := b.Sub(tui.Rect{Y: b.Height() - 1, W: b.Width(), H: 1})
	row.Fill(row.Rect(), ' ', tui.Style{})
	row.Put(tui.Truncate(" "+m.notice, row.Width(), m.theme.ASCII), 0, 0, m.theme.Accent)
}
