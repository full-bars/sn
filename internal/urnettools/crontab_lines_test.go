package urnettools

import (
	"slices"
	"testing"
)

func TestCrontabLinesKeepsBlankLines(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		want      []string
	}{
		{"blank lines", "# jobs\n\n0 1 * * * a\n\n0 2 * * * b\n", []string{"# jobs", "", "0 1 * * * a", "", "0 2 * * * b"}},
		{"no final newline", "0 1 * * * a", []string{"0 1 * * * a"}},
		{"empty", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := crontabLines(tc.out); !slices.Equal(got, tc.want) {
				t.Fatalf("lines = %q, want %q", got, tc.want)
			}
		})
	}
}
