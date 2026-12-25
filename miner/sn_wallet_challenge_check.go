package miner

// The legacy wallet path signs a sign-in challenge with the coldkey. A sign-in
// challenge is also a wallet login, so this check decides what an API endpoint
// can get the coldkey to sign.

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/urfoundation/sn/operatorlist"
)

// The exact text the server formats: a title, the challenge (a token, and for a
// bound challenge the operator that issued it) and the server time.
var snChallengeMessagePattern = regexp.MustCompile(`^Sign in to URnetwork\nChallenge: ([A-Za-z0-9+/_-]{16,128}={0,2}(?: for ([^ \n]+))?)\nTimestamp: ([1-9][0-9]{0,11})$`)

// a challenge lives 5 minutes; allow clock skew on top
const snChallengeClockSkew = 10 * time.Minute

// replaced by tests, whose challenges carry a fixed time
var snChallengeNow = time.Now

// snCheckWalletChallenge refuses a message that the coldkey must not sign.
//
// The message must be a sign-in challenge that carries the issued token and a
// current time. A challenge bound to an operator is accepted only from an API
// host under that operator's domain, so one operator cannot pass on another's
// challenge. A challenge bound to no operator is accepted everywhere it is
// presented, so it is taken only from the main API. A loopback API is a local
// test deployment.
func snCheckWalletChallenge(apiUrl string, message string, challenge string) error {
	refuse := func(reason string) error {
		return fmt.Errorf("wallet challenge: %s; refusing to sign it", reason)
	}
	u, err := url.Parse(apiUrl)
	if err != nil || u.Hostname() == "" {
		return refuse("the api url has no host")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	loopback := operatorlist.LoopbackHost(host)
	if !loopback && u.Scheme != "https" {
		return refuse("the api url is not https")
	}
	match := snChallengeMessagePattern.FindStringSubmatch(message)
	if match == nil {
		return refuse("the message is not a sign-in challenge")
	}
	if challenge == "" || match[1] != challenge {
		return refuse("the message does not carry the issued challenge")
	}
	switch operator := match[2]; {
	case operator == "":
		if !loopback && host != defaultAPIHost {
			return refuse("the challenge names no operator and does not come from https://" + defaultAPIHost)
		}
	case !operatorlist.ValidDomain(operator):
		return refuse("the challenge names no valid operator domain")
	case !loopback && !operatorlist.HostInDomain(host, operator):
		return refuse(fmt.Sprintf("the challenge is for the operator %s and the api url is not under it", operator))
	}
	issued, err := strconv.ParseInt(match[3], 10, 64)
	if err != nil {
		return errors.New("wallet challenge: the challenge time is not a number; refusing to sign it")
	}
	if skew := snChallengeNow().Sub(time.Unix(issued, 0)); skew < -snChallengeClockSkew || snChallengeClockSkew < skew {
		return refuse("the challenge time is far from the local clock (check the clock of this host)")
	}
	return nil
}
