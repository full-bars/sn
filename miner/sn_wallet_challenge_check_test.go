package miner

import (
	"strings"
	"testing"
	"time"
)

func TestSnCheckWalletChallenge(t *testing.T) {
	previous := snChallengeNow
	snChallengeNow = func() time.Time { return time.Unix(1700000000, 0) }
	t.Cleanup(func() { snChallengeNow = previous })

	token := strings.Repeat("A", 43) + "="
	message := func(challenge string, timestamp string) string {
		return "Sign in to URnetwork\nChallenge: " + challenge + "\nTimestamp: " + timestamp
	}
	bound := token + " for bringyour.com"
	for _, c := range []struct {
		name, apiUrl, message, challenge string
		ok                               bool
	}{
		{"unbound from the main api", DefaultApiUrl, message(token, "1700000000"), token, true},
		{"bound from the main api", DefaultApiUrl, message(bound, "1700000000"), bound, true},
		{"bound from another operator's api", "https://api.example.net", message(token+" for example.net", "1700000000"), token + " for example.net", true},
		{"local test api", "http://127.0.0.1:8080", message(token, "1700000000"), token, true},
		{"another operator's challenge passed on", "https://api.example.net", message(bound, "1700000000"), bound, false},
		{"unbound from another host", "https://api.example.net", message(token, "1700000000"), token, false},
		{"not https", "http://api.bringyour.com", message(token, "1700000000"), token, false},
		{"other text", DefaultApiUrl, "I give my coldkey to example.net", token, false},
		{"extra line", DefaultApiUrl, message(token, "1700000000") + "\nand more", token, false},
		{"another token", DefaultApiUrl, message(token, "1700000000"), strings.Repeat("B", 44), false},
		{"no token issued", DefaultApiUrl, message(token, "1700000000"), "", false},
		{"bad operator", DefaultApiUrl, message(token+" for localhost", "1700000000"), token + " for localhost", false},
		{"old", DefaultApiUrl, message(token, "1699990000"), token, false},
		{"future", DefaultApiUrl, message(token, "1700010000"), token, false},
	} {
		if err := snCheckWalletChallenge(c.apiUrl, c.message, c.challenge); (err == nil) != c.ok {
			t.Errorf("%s: err %v, want accepted %t", c.name, err, c.ok)
		}
	}
}
