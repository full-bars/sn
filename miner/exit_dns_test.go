package miner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Synthetic DNS over HTTPS servers, at documentation addresses.
var minerTestDohUrls = []string{
	"https://192.0.2.1/dns-query",
	"https://198.51.100.2/dns-query",
	"https://203.0.113.3/dns-query",
}

// minerTestExitDns makes the servers whose hosts answering names answer, and
// records what each was asked.
func minerTestExitDns(t *testing.T, answering map[string]bool) *[]string {
	t.Helper()
	asked := &[]string{}
	var stateLock sync.Mutex
	previous := minerExitDnsQuery
	minerExitDnsQuery = func(ctx context.Context, dohUrl string, name string) bool {
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			*asked = append(*asked, dohUrl+" "+name)
		}()
		if _, ok := ctx.Deadline(); !ok {
			t.Error("an exit DNS query without the budget's deadline")
		}
		for host, answers := range answering {
			if answers && strings.Contains(dohUrl, "//"+host+"/") {
				return true
			}
		}
		return false
	}
	t.Cleanup(func() { minerExitDnsQuery = previous })
	return asked
}

// A network that blocks DNS over HTTPS fails every lookup through the
// provider at DNS, as the quality check's dial_dns does for providers in
// some countries; doctor says so, with what does and doesn't fix it. One
// server that answers is enough, since clients race them.
func TestDoctorExitDnsFailsOnlyWhenNoServerAnswers(t *testing.T) {
	timeout := 5 * time.Second
	asked := minerTestExitDns(t, map[string]bool{})
	result := checkMinerExitDns(t.Context(), timeout, minerTestDohUrls)
	if result.ok() || len(*asked) != len(minerTestDohUrls) {
		t.Fatalf("no server answered: ok=%v asked=%v", result.ok(), *asked)
	}
	for _, query := range *asked {
		if !strings.HasSuffix(query, " "+minerExitDnsName) {
			t.Fatalf("asked %q", query)
		}
	}
	if detail := result.detail(); !strings.Contains(detail, "none of the 3 encrypted DNS servers") || !strings.Contains(detail, "within 5s") {
		t.Fatalf("detail %q", detail)
	}
	if summary := result.summary(); !strings.Contains(summary, "at DNS") || !strings.Contains(summary, "192.0.2.1, 198.51.100.2, 203.0.113.3") {
		t.Fatalf("summary %q", summary)
	}
	if fix := result.fix(false); !strings.Contains(fix, "provider proxy add <host:port>") || strings.Contains(fix, "proxy slots' exits") {
		t.Fatalf("fix %q", fix)
	}
	if fix := result.fix(true); !strings.Contains(fix, "proxy slots' exits leave through their proxies") {
		t.Fatalf("fix with proxy slots %q", fix)
	}

	finding := result.finding(time.Now(), false)
	if finding == nil || finding.Code != minerFindingExitDnsBlocked || !strings.HasPrefix(finding.Summary, "None of the 3") || !strings.Contains(finding.Fix, "provider proxy add") {
		t.Fatalf("finding %+v", finding)
	}
	// The finding names the direct slot it checked and limits its
	// conclusion to that path; with proxy slots it also says their exits
	// leave through their proxies, instead of claiming every lookup
	// through this device fails.
	if !strings.Contains(finding.Title, "through the direct slot") || !strings.Contains(finding.Summary, "through the direct slot") || strings.Contains(finding.Summary, "through this device") || strings.Contains(finding.Fix, "proxy slots' exits") {
		t.Fatalf("direct-slot finding %+v", finding)
	}
	proxiedFinding := result.finding(time.Now(), true)
	if proxiedFinding == nil || !strings.Contains(proxiedFinding.Title, "through the direct slot") || !strings.Contains(proxiedFinding.Summary, "through the direct slot") || strings.Contains(proxiedFinding.Summary, "through this device") || !strings.Contains(proxiedFinding.Fix, "proxy slots' exits leave through their proxies") {
		t.Fatalf("proxied finding %+v", proxiedFinding)
	}

	minerTestExitDns(t, map[string]bool{"198.51.100.2": true})
	result = checkMinerExitDns(t.Context(), timeout, minerTestDohUrls)
	if !result.ok() || !strings.Contains(result.detail(), "1 of the 3") || !strings.Contains(result.detail(), "no answer from 192.0.2.1, 203.0.113.3") || result.finding(time.Now(), false) != nil {
		t.Fatalf("one server answered: %q", result.detail())
	}
	minerTestExitDns(t, map[string]bool{"192.0.2.1": true, "198.51.100.2": true, "203.0.113.3": true})
	if result := checkMinerExitDns(t.Context(), timeout, minerTestDohUrls); !result.ok() || !strings.HasPrefix(result.detail(), "all 3 encrypted DNS servers") {
		t.Fatalf("every server answered: %q", result.detail())
	}
}

// The running miner's check sets its finding when no server answers and
// reports it, clears it once one does, and changes nothing for a stopped run.
func TestMinerExitDnsCheckSetsAndClearsItsFinding(t *testing.T) {
	reports := []minerFinding{}
	check := &minerExitDnsCheck{
		settings: &minerExitDnsCheckSettings{QueryTimeout: 5 * time.Second},
		dohUrls:  minerTestDohUrls,
		findings: newMinerFindings(),
		report:   func(finding minerFinding) { reports = append(reports, finding) },
	}
	minerTestExitDns(t, map[string]bool{})
	check.check(t.Context())
	if current := check.findings.current(); len(current) != 1 || current[0].Code != minerFindingExitDnsBlocked || len(reports) != 1 || !strings.Contains(reports[0].Title, "DNS lookups through the direct slot fail") {
		t.Fatalf("no server answered: findings %+v, reports %+v", current, reports)
	}
	// With proxy slots the reported finding carries the clarification
	// that their exits leave through their proxies.
	check.proxied = true
	reports = nil
	check.check(t.Context())
	if len(reports) != 1 || !strings.Contains(reports[0].Fix, "proxy slots' exits leave through their proxies") || strings.Contains(reports[0].Summary, "through this device") {
		t.Fatalf("proxied run: reports %+v", reports)
	}
	check.proxied = false
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	minerTestExitDns(t, map[string]bool{"203.0.113.3": true})
	check.check(canceled)
	if len(check.findings.current()) != 1 {
		t.Fatal("a stopped run's check changed the finding")
	}
	check.check(t.Context())
	if current := check.findings.current(); len(current) != 0 || len(reports) != 1 {
		t.Fatalf("a server answered: findings %+v, reports %d", current, len(reports))
	}
}

// The loop checks FirstCheckDelay after it starts, and its stop joins it.
func TestMinerExitDnsCheckLoopChecksAndJoins(t *testing.T) {
	minerTestExitDns(t, map[string]bool{})
	reported := make(chan minerFinding, 1)
	check := &minerExitDnsCheck{
		settings: &minerExitDnsCheckSettings{FirstCheckDelay: 0, CheckInterval: time.Hour, QueryTimeout: 5 * time.Second},
		dohUrls:  minerTestDohUrls,
		findings: newMinerFindings(),
		report:   func(finding minerFinding) { reported <- finding },
	}
	stop := check.start(t.Context())
	select {
	case finding := <-reported:
		if finding.Code != minerFindingExitDnsBlocked {
			t.Fatalf("finding %+v", finding)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the exit DNS check never checked")
	}
	stop()
}

// Shutdown never waits on a blocked report write: the loop's stop returns
// while a check's report (a framed block to a full log pipe) is stuck.
func TestMinerExitDnsCheckStopDoesNotWaitForBlockedReport(t *testing.T) {
	minerTestExitDns(t, map[string]bool{})
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	released := false
	unblock := func() {
		if !released {
			released = true
			close(release)
		}
	}
	defer unblock()
	check := &minerExitDnsCheck{
		settings: &minerExitDnsCheckSettings{FirstCheckDelay: 0, CheckInterval: time.Hour, QueryTimeout: 5 * time.Second},
		dohUrls:  minerTestDohUrls,
		findings: newMinerFindings(),
		report: func(minerFinding) {
			once.Do(func() { close(entered) })
			<-release
		},
	}
	stop := check.start(t.Context())
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the exit DNS check never reported")
	}
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		unblock()
		<-stopped
		t.Fatal("stop waited on a blocked report write")
	}
}

// minerTestDnsWire builds a real DNS wire response to an A query for
// minerExitDnsName with the given header and answer records.
func minerTestDnsWire(t *testing.T, header dnsmessage.Header, add func(*dnsmessage.Builder)) []byte {
	t.Helper()
	name := dnsmessage.MustNewName(minerExitDnsName + ".")
	builder := dnsmessage.NewBuilder(nil, header)
	if err := builder.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := builder.Question(dnsmessage.Question{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}); err != nil {
		t.Fatal(err)
	}
	if err := builder.StartAnswers(); err != nil {
		t.Fatal(err)
	}
	add(&builder)
	wire, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func minerTestDnsHeader(name string, recordType dnsmessage.Type) dnsmessage.ResourceHeader {
	return dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Type: recordType, Class: dnsmessage.ClassINET, TTL: 300}
}

func minerTestDnsA(t *testing.T, name string, addr string) func(*dnsmessage.Builder) {
	t.Helper()
	return func(builder *dnsmessage.Builder) {
		if err := builder.AResource(minerTestDnsHeader(name, dnsmessage.TypeA), dnsmessage.AResource{A: netip.MustParseAddr(addr).As4()}); err != nil {
			t.Fatal(err)
		}
	}
}

func minerTestDnsCname(t *testing.T, name string, target string) func(*dnsmessage.Builder) {
	t.Helper()
	return func(builder *dnsmessage.Builder) {
		if err := builder.CNAMEResource(minerTestDnsHeader(name, dnsmessage.TypeCNAME), dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(target)}); err != nil {
			t.Fatal(err)
		}
	}
}

func minerTestDnsAAAA(t *testing.T, name string, addr string) func(*dnsmessage.Builder) {
	t.Helper()
	return func(builder *dnsmessage.Builder) {
		if err := builder.AAAAResource(minerTestDnsHeader(name, dnsmessage.TypeAAAA), dnsmessage.AAAAResource{AAAA: netip.MustParseAddr(addr).As16()}); err != nil {
			t.Fatal(err)
		}
	}
}

func minerTestDnsAnswers(t *testing.T, add ...func(*dnsmessage.Builder)) func(*dnsmessage.Builder) {
	t.Helper()
	return func(builder *dnsmessage.Builder) {
		for _, one := range add {
			one(builder)
		}
	}
}

var minerTestDnsSuccessHeader = dnsmessage.Header{Response: true, RecursionDesired: true, RecursionAvailable: true, RCode: dnsmessage.RCodeSuccess}

// A pass needs a usable address record for the asked name: an A record with
// a real address, directly or through the answer's CNAME chain. A CNAME
// alone, an AAAA answer to an A query, an unspecified address, an address
// for another name, a truncated response and an error code all fail, even
// though each carries an answer header a looser check would accept.
func TestMinerExitDnsWireOkNeedsUsableAddress(t *testing.T) {
	question := minerExitDnsName + "."
	target := "target.example.net."
	cases := []struct {
		name   string
		header dnsmessage.Header
		add    func(*dnsmessage.Builder)
		want   bool
	}{
		{"usable A", minerTestDnsSuccessHeader, minerTestDnsA(t, question, "93.184.216.34"), true},
		{"CNAME then A", minerTestDnsSuccessHeader, minerTestDnsAnswers(t, minerTestDnsCname(t, question, target), minerTestDnsA(t, target, "93.184.216.34")), true},
		{"A before CNAME", minerTestDnsSuccessHeader, minerTestDnsAnswers(t, minerTestDnsA(t, target, "93.184.216.34"), minerTestDnsCname(t, question, target)), true},
		{"two-step chain reverse order", minerTestDnsSuccessHeader, minerTestDnsAnswers(t, minerTestDnsA(t, target, "93.184.216.34"), minerTestDnsCname(t, "mid.example.net.", target), minerTestDnsCname(t, question, "mid.example.net.")), true},
		{"CNAME loop without A", minerTestDnsSuccessHeader, minerTestDnsAnswers(t, minerTestDnsCname(t, question, "loop1.example.net."), minerTestDnsCname(t, "loop1.example.net.", "loop2.example.net."), minerTestDnsCname(t, "loop2.example.net.", "loop1.example.net.")), false},
		{"unrelated A with CNAME chain", minerTestDnsSuccessHeader, minerTestDnsAnswers(t, minerTestDnsCname(t, question, target), minerTestDnsA(t, "other.example.net.", "93.184.216.34")), false},
		{"CNAME only", minerTestDnsSuccessHeader, minerTestDnsCname(t, question, target), false},
		{"AAAA only", minerTestDnsSuccessHeader, minerTestDnsAAAA(t, question, "2606:2800:220:1:248:1893:25c8:1946"), false},
		{"unspecified A", minerTestDnsSuccessHeader, minerTestDnsA(t, question, "0.0.0.0"), false},
		{"A for another name", minerTestDnsSuccessHeader, minerTestDnsA(t, "other.example.net.", "93.184.216.34"), false},
		{"no answers", minerTestDnsSuccessHeader, func(*dnsmessage.Builder) {}, false},
		{"truncated with A", dnsmessage.Header{Response: true, Truncated: true, RecursionAvailable: true, RCode: dnsmessage.RCodeSuccess}, minerTestDnsA(t, question, "93.184.216.34"), false},
		{"NXDomain with A", dnsmessage.Header{Response: true, RecursionAvailable: true, RCode: dnsmessage.RCodeNameError}, minerTestDnsA(t, question, "93.184.216.34"), false},
	}
	// A wire-level truncated answer (the message ends inside the record)
	// is covered by the query test's CNAME case only insofar as parsing
	// must not accept a partial record; the table's truncated header
	// covers the TC flag.
	for _, c := range cases {
		wire := minerTestDnsWire(t, c.header, c.add)
		if got := minerExitDnsWireOk(wire, minerExitDnsName); got != c.want {
			t.Errorf("%s: wire ok = %v, want %v", c.name, got, c.want)
		}
	}
	if minerExitDnsWireOk([]byte{0, 1, 2}, minerExitDnsName) {
		t.Error("a three-byte message counted as an answer")
	}
}

// The real query path over a loopback server: the wire responses above,
// served as DNS over HTTPS, pass and fail the same way.
func TestMinerExitDnsQueryWireResponses(t *testing.T) {
	question := minerExitDnsName + "."
	target := "target.example.net."
	cases := []struct {
		name string
		wire []byte
		want bool
	}{
		{"usable A", minerTestDnsWire(t, minerTestDnsSuccessHeader, minerTestDnsA(t, question, "93.184.216.34")), true},
		{"CNAME only", minerTestDnsWire(t, minerTestDnsSuccessHeader, minerTestDnsCname(t, question, target)), false},
		{"unusable address", minerTestDnsWire(t, minerTestDnsSuccessHeader, minerTestDnsA(t, question, "0.0.0.0")), false},
	}
	for _, c := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/dns-message")
			_, _ = w.Write(c.wire)
		}))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		got := minerExitDnsQuery(ctx, server.URL+"/dns-query", minerExitDnsName)
		cancel()
		server.Close()
		if got != c.want {
			t.Errorf("%s: query = %v, want %v", c.name, got, c.want)
		}
	}
}
