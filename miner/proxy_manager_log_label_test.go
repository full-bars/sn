package miner

import (
	"strings"
	"testing"
)

func TestURLSourceLabelsAtSignsAndPositions(t *testing.T) {
	urls := []string{"https://example.com/lists/@team/list?secret=foo", "https://user:12345/ss@host/list", "https://user.name:12345/ss@host/list", "https://[2001:db8::1]/@team/list", "https://example.com/list?secret=x@y", "https://TOKEN/x@host/list", "https://localhost/@team/list"}
	want := []string{"example.com/lists/@team/list", "source 2 of 7 (https)", "source 3 of 7 (https)", "[2001:db8::1]/@team/list", "source 5 of 7 (https)", "source 6 of 7 (https)", "source 7 of 7 (https)"}
	got := urlSourceLabels(urls)
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("label[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestURLLabelRedactsCredentialPathSegments(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want string
	}{
		{"token in path",
			"https://lists.example.com/token/abcd1234ABCD/lists/http.txt",
			"lists.example.com/token/[redacted]/lists/http.txt"},
		{"key path segment",
			"https://api.example.org/key/0123456789abcdef0123456789abcdef/data.json",
			"api.example.org/key/[redacted]/data.json"},
		{"long opaque literal segment",
			"https://example.com/v2/ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz/list",
			"example.com/v2/[redacted]/list"},
		{"keep normal disambiguating path",
			"https://example.com/proxies/us-east/list.txt",
			"example.com/proxies/us-east/list.txt"},
		{"filename with dot is kept",
			"https://example.com/us-east/http.txt",
			"example.com/us-east/http.txt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := urlSourceLabels([]string{tc.url})[0]
			if got != tc.want {
				t.Errorf("label(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
	// The redaction must never leak the credential content.
	leaky := urlSourceLabels([]string{"https://lists.example.com/token/SUPERSECRET!!!/list"})[0]
	if strings.Contains(leaky, "SUPERSECRET") {
		t.Errorf("token leaked through path redaction: %q", leaky)
	}
}

func TestURLLabelRedactsEncodedSlashTokens(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want string
	}{
		{"encoded slash after a keyword",
			"https://lists.example.com/token/abc%2FSECRET/list",
			"lists.example.com/token/[redacted]/list"},
		{"encoded slash in a long opaque segment",
			"https://h.example/api/" + strings.Repeat("A", 20) + "%2F" + strings.Repeat("B", 20) + "/x",
			"h.example/api/[redacted]/x"},
		{"percent-encoded keyword",
			"https://h.example/%74oken/SECRET123/list",
			"h.example/%74oken/[redacted]/list"},
		{"lowercase encoded slash",
			"https://h.example/key/abc%2fSECRET/list",
			"h.example/key/[redacted]/list"},
		{"ordinary encoded segment is kept",
			"https://h.example/my%20list/all",
			"h.example/my%20list/all"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := urlSourceLabels([]string{tc.url})[0]
			if got != tc.want {
				t.Errorf("label(%q) = %q, want %q", tc.url, got, tc.want)
			}
			if strings.Contains(got, "SECRET") || strings.Contains(got, "AAAA") || strings.Contains(got, "BBBB") {
				t.Errorf("secret leaked into %q", got)
			}
		})
	}
}

func TestURLLabelUnparseableURLNeverLeaksItsPath(t *testing.T) {
	for _, raw := range []string{
		"https://h.example/token/SEC%RET/list",
		"https://user:pw@h.example/token/SEC%RET/list?x=1",
	} {
		got := urlSourceLabels([]string{raw})[0]
		if strings.Contains(got, "SEC") || strings.Contains(got, "pw@") || strings.Contains(got, "token") {
			t.Errorf("label(%q) = %q leaks the path or credentials", raw, got)
		}
		if !strings.Contains(got, "h.example") {
			t.Errorf("label(%q) = %q lost the host", raw, got)
		}
	}
}

func TestURLLabelUnparseableWithSlashInUserinfoLeaksNothing(t *testing.T) {
	for _, raw := range []string{
		"https://user:pa/ss@host.example/x",
		"https://user:12345/ss@host.example/x",
		"https://h.example/@SECRET/x%zz",
	} {
		got := urlSourceLabels([]string{raw})[0]
		for _, leak := range []string{"user", "pa", "12345", "SECRET", "ss"} {
			if strings.Contains(got, leak) && !strings.Contains(got, "unparseable") {
				t.Errorf("label(%q) = %q leaks %q", raw, got, leak)
			}
		}
		if got != "source 1 of 1 (https)" {
			t.Errorf("label(%q) = %q, want the placeholder", raw, got)
		}
	}
	// An unparseable URL with a normal authority still keeps its host.
	if got := urlSourceLabels([]string{"https://user:pw@h.example/token/SEC%RET/list"})[0]; got != "h.example" {
		t.Errorf("normal authority: label = %q, want h.example", got)
	}
}

func TestURLLabelRedactsDottedTokensButKeepsFilenames(t *testing.T) {
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dBjftJeZ4CVPmB92K27uhbUJU1p1r"
	cases := []struct{ url, want string }{
		{"https://h.example/api/" + jwt + "/list", "h.example/api/[redacted]/list"},
		{"https://h.example/" + jwt, "h.example/[redacted]"},
		{"https://h.example/proxies/http.txt", "h.example/proxies/http.txt"},
		{"https://h.example/socks5-proxies-us-east-2026.09.24.list.txt", "h.example/socks5-proxies-us-east-2026.09.24.list.txt"},
		{"https://h.example/v1.2.3/list.txt", "h.example/v1.2.3/list.txt"},
	}
	for _, tc := range cases {
		got := urlSourceLabels([]string{tc.url})[0]
		if got != tc.want {
			t.Errorf("label(%q) = %q, want %q", tc.url, got, tc.want)
		}
		if strings.Contains(got, "eyJ") {
			t.Errorf("token leaked into %q", got)
		}
	}
}

func TestURLLabelHostlessAndSchemelessURLsNeverLeakTheirPath(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"https:/h.example/token/SECRET/list", "h.example"},
		{"https:///h.example/token/SECRET/list", "h.example"},
		{"h.example/token/SECRET/list", "h.example"},
		{"user:pw@h.example/token/SECRET/list", "h.example"},
		{"user:pa/ss@h.example/token/SECRET", "source 1 of 1 (url)"},
		{"https://user:pa?ss@h.example/token/SECRET", "source 1 of 1 (https)"},
		{"user:pw@h.example/token/SECRET?x=y", "h.example"},
		{"not a url at all", "not a url at all"},
	}
	for _, tc := range cases {
		got := urlSourceLabels([]string{tc.raw})[0]
		if got != tc.want {
			t.Errorf("label(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if strings.Contains(got, "SECRET") || strings.Contains(got, "pw@") {
			t.Errorf("label(%q) = %q leaks", tc.raw, got)
		}
	}
}

func TestURLSourceLabelsHideADotlessHostWithAnAtSignInThePath(t *testing.T) {
	urls := []string{"https://TOKEN/x@host/list", "https://localhost/@team/list", "https://example.com/@team/list"}
	want := []string{"source 1 of 3 (https)", "source 2 of 3 (https)", "example.com/@team/list"}
	got := urlSourceLabels(urls)
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("label[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}
