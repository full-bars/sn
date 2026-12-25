package urnettools

import "strings"

// crontabLines splits the output of `crontab -l` and keeps blank lines, so a
// rewrite leaves the user's own layout alone. An empty crontab has no lines.
func crontabLines(out string) []string {
	if out == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n")
}
