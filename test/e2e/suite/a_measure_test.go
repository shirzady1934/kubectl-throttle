// SPDX-License-Identifier: GPL-3.0-or-later

//go:build e2e

package suite

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Phase A: what observe measures, against exact client-side counts. The load
// generators send only inside each session's counting window, so every request
// the client completed must be counted once, and nothing else.

const obsFor = 2*time.Minute + 30*time.Second // counting window = obsFor − 30s max-request

// A service far below its limit: clear, no throttling, exact counts, health
// checks excluded.
func TestA_ControlClear(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "clear")
	Server{NS: ns, Name: "api", Limit: "2", Args: []string{"-cpu", "2ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "50", "-conns", "4"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	r := o.result(t)
	c := loadReport(t, ns, "load")
	p := r.port(t, "app", 8080, false)
	ct := r.container(t, "app")
	if p.Verdict != "clear" && p.Verdict != "not enough data" {
		t.Errorf("verdict %q, want clear", p.Verdict)
	}
	if ct.ThrottledPeriods != 0 || ct.Coverage.ThrottleEvents != 0 {
		t.Errorf("throttling below the limit: %d periods, %d hook events", ct.ThrottledPeriods, ct.Coverage.ThrottleEvents)
	}
	if p.Share != 0 {
		t.Errorf("throttle share %v, want 0", p.Share)
	}
	exact(t, r, p, ct, c.Requests, c)
	if ct.Coverage.HealthExcluded == 0 {
		t.Errorf("no health-check connection excluded, but the readiness probe hits port 8080 every second")
	}
	if len(r.NotCovered) != 0 {
		t.Errorf("nodes not covered: %v", r.NotCovered)
	}
}

// An I/O-bound service: long requests but no CPU pressure, so clear.
func TestA_ControlIOBound(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "io")
	Server{NS: ns, Name: "api", Limit: "1", Args: []string{"-cpu", "200us", "-sleep", "30ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "130", "-conns", "16"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	r := o.result(t)
	c := loadReport(t, ns, "load")
	p := r.port(t, "app", 8080, false)
	if p.Verdict != "clear" {
		t.Errorf("verdict %q, want clear", p.Verdict)
	}
	if p.P50Ns < 30e6 {
		t.Errorf("p50 %s, below the 30ms sleep", ms(p.P50Ns))
	}
	exact(t, r, p, r.container(t, "app"), c.Requests, c)
}

// No CPU limit: the report says so, exit 0, and no probe is started.
func TestA_ControlNoLimit(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "nolimit")
	Server{NS: ns, Name: "api", Replicas: 1}.deploy(t)
	out, errs, err := kt(t, "-n", ns, "observe", "deploy/api", "--for", "1m")
	if err != nil {
		t.Fatalf("exit %v, want 0", err)
	}
	if !strings.Contains(out, "no container has a CPU limit") {
		t.Errorf("stdout %q does not say there is no CPU limit", out)
	}
	if strings.Contains(errs, "Session ") {
		t.Errorf("probes were started for a workload with no limit: %s", errs)
	}
}

// Keep-alive connections opened before the probe attached, but idle, are
// adopted, and since nothing was received on them yet, their first request is
// counted like every later one.
func TestA_ExactAdopted(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "adopt")
	const conns = 8
	Server{NS: ns, Name: "api", Limit: "2", Args: []string{"-cpu", "1ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "150", "-conns", "8", "-dial-early"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	r := o.result(t)
	c := loadReport(t, ns, "load")
	p := r.port(t, "app", 8080, false)
	ct := r.container(t, "app")
	if ct.Coverage.Adopted != conns {
		t.Errorf("adopted %d connections, want %d", ct.Coverage.Adopted, conns)
	}
	if c.Errors != 0 {
		t.Errorf("%d client errors: the early connections were closed", c.Errors)
	}
	exact(t, r, p, ct, c.Requests, c)

	// The session rebuilds to the same report from the probes' final summaries.
	out, errs, err := kt(t, "observe", "--session", r.Session, "-o", "json")
	if err != nil {
		t.Fatalf("rebuild: %v\n%s\n%s", err, out, errs)
	}
	var rb Report
	if err := json.Unmarshal([]byte(out), &rb); err != nil {
		t.Fatalf("rebuild output: %v\n%s", err, out)
	}
	if got := rb.port(t, "app", 8080, false); got.Requests != p.Requests || got.P99Ns != p.P99Ns {
		t.Errorf("rebuild: %d requests p99 %s, live: %d requests p99 %s", got.Requests, ms(got.P99Ns), p.Requests, ms(p.P99Ns))
	}
}

// One connection per request: every request is a new connection.
func TestA_ExactNewConn(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "newconn")
	Server{NS: ns, Name: "api", Limit: "2", Args: []string{"-cpu", "1ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "100", "-conns", "16", "-new-conn"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	r := o.result(t)
	c := loadReport(t, ns, "load")
	p := r.port(t, "app", 8080, false)
	ct := r.container(t, "app")
	exact(t, r, p, ct, c.Requests, c)
	if ct.Coverage.NewConns < c.Conns {
		t.Errorf("tool saw %d new connections, client opened %d", ct.Coverage.NewConns, c.Conns)
	}
}

// Responses in two sends with a pause between, each on its own connection
// that the server closes: a window ends at the last send, so p50 covers the
// pause; a skipped last send before the close is taken out, not kept short.
func TestA_SplitClose(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "split")
	Server{NS: ns, Name: "api", Limit: "2", Args: []string{"-cpu", "1ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-path", "/?close=1&split=20ms", "-rate", "100", "-conns", "16", "-new-conn"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	r := o.result(t)
	c := loadReport(t, ns, "load")
	p := r.port(t, "app", 8080, false)
	exact(t, r, p, r.container(t, "app"), c.Requests, c)
	if p.P50Ns < 20e6 {
		t.Errorf("p50 %.1f ms: windows end before the second send", p.P50Ns/1e6)
	}
}

// Large responses to pipelined requests: the server processes the next
// requests while it is still sending (backlog flushes inside sendmsg). That
// is not a skipped hook, so it must not count as a hook gap.
func TestA_LargePipelined(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "bigpipe")
	Server{NS: ns, Name: "api", Limit: "2", Args: []string{"-cpu", "1ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-path", "/?size=1048576", "-rate", "20", "-conns", "4", "-pipeline", "4"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	r := o.result(t)
	c := loadReport(t, ns, "load")
	ct := r.container(t, "app")
	if c.Requests == 0 || c.Errors != 0 {
		t.Fatalf("client: %+v", c)
	}
	if gaps, misses := ct.Coverage.HookGaps, r.sockMisses(); gaps > misses {
		t.Errorf("%d hook gaps but only %d skipped socket hook runs: sends in progress were taken for unseen ones", gaps, misses)
	}
}

// TLS in the app: the first two windows of each connection (handshake and
// session tickets) are reported apart, the requests in the headline.
func TestA_TLS(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "tls")
	const conns = 4
	Server{NS: ns, Name: "api", Limit: "2", TLS: true, Args: []string{"-cpu", "1ms", "-ports", "8080,8443:tls"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:443", "-tls", "-rate", "80", "-conns", "4"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	r := o.result(t)
	c := loadReport(t, ns, "load")
	p := r.port(t, "app", 8443, false)
	first := r.port(t, "app", 8443, true)
	if gaps := r.container(t, "app").Coverage.HookGaps; p.Requests+gaps > c.Requests || p.Requests+gaps < c.Requests-conns {
		t.Errorf("headline counted %d requests, client completed %d on %d connections", p.Requests, c.Requests, conns)
	}
	if first.Requests < conns || first.Requests > 2*conns+conns {
		t.Errorf("%d TLS first windows, want about %d (two per connection)", first.Requests, 2*conns)
	}
}

// Streams longer than --max-request leave the p99 and count as too long,
// including removals long after the stream's block was read (corrections).
func TestA_TooLong(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "toolong")
	Server{NS: ns, Name: "api", Limit: "2", Args: []string{"-cpu", "1ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "50", "-conns", "4"}}.deploy(t)
	Load{NS: ns, Name: "streams", Args: []string{"-target", "api:80", "-path", "/stream?every=5s&for=45s",
		"-rate", "0.3", "-conns", "30", "-new-conn", "-timeout", "2m"}}.deploy(t)
	// Requests the server reads and closes without answering.
	Load{NS: ns, Name: "closer", Args: []string{"-target", "api:80", "-path", "/close", "-rate", "2", "-conns", "4", "-new-conn"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	loadInside(t, ns, "streams", o)
	loadInside(t, ns, "closer", o)
	r := o.result(t)
	c := loadReport(t, ns, "load")
	s := loadReport(t, ns, "streams")
	cl := loadReport(t, ns, "closer")
	p := r.port(t, "app", 8080, false)
	ct := r.container(t, "app")
	exact(t, r, p, ct, c.Requests, c) // the short ones only; streams are too long, closes have no response
	if ct.Coverage.TooLong < s.Requests {
		t.Errorf("%d windows too long, client ran %d streams", ct.Coverage.TooLong, s.Requests)
	}
	if p.P99Ns > 1e9 {
		t.Errorf("p99 %s: streams leaked into the latency", ms(p.P99Ns))
	}
	if ct.Coverage.Corrections == 0 {
		t.Errorf("no correction events, but every stream was removed after its block was read")
	}
	// The server's FIN is not a response: each close is a request without one.
	if cl.Errors == 0 || ct.Coverage.NoSend != cl.Errors {
		t.Errorf("%d requests closed without a response, %d counted as without a response", cl.Errors, ct.Coverage.NoSend)
	}
}

// HTTP pipelining: requests that arrive together make one window.
func TestA_Pipelining(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "pipe")
	Server{NS: ns, Name: "api", Limit: "2", Args: []string{"-cpu", "1ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "30", "-conns", "4", "-pipeline", "4"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	r := o.result(t)
	c := loadReport(t, ns, "load")
	p := r.port(t, "app", 8080, false)
	if w := p.Requests + r.container(t, "app").Coverage.HookGaps; c.Requests == 0 || w < c.Requests/4 || w > c.Requests {
		t.Errorf("tool counted %d windows for %d pipelined requests (4 per send)", p.Requests, c.Requests)
	}
}

// A saturated limit: suspect, a suggestion above the limit, a trial command.
func TestA_Saturated(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "sat")
	// 250 req/s × 2 ms = 0.5 CPU against 4 × 100m: well over the limit, and
	// small next to the host, so throttling, not host contention, makes the
	// tail.
	Server{NS: ns, Name: "api", Replicas: 4, Limit: "100m", Args: []string{"-cpu", "2ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "250", "-conns", "32"}}.deploy(t)
	o := observe(t, ns, "deploy/api", obsFor)
	loadInside(t, ns, "load", o)
	r := o.result(t)
	c := loadReport(t, ns, "load")
	p := r.port(t, "app", 8080, false)
	if p.Verdict != "suspect" {
		t.Fatalf("verdict %q, share %.3f, want suspect", p.Verdict, p.Share)
	}
	exact(t, r, p, r.container(t, "app"), c.Requests, c)
	if p.Suggestion == nil {
		t.Fatalf("suspect without a suggestion")
	}
	if s := p.Suggestion; !s.CantTell && (s.Suggested == nil || s.Suggested.MilliCPU <= 100) {
		t.Errorf("suggestion %+v is not above the 100m limit", s)
	}
	if !strings.Contains(r.TrialCmd, "--limit") {
		t.Errorf("no trial command: %q", r.TrialCmd)
	}
	ct := r.container(t, "app")
	if ct.ThrottledPeriods == 0 || ct.Coverage.ThrottleEvents == 0 || ct.Runs == 0 {
		t.Errorf("saturated but %d throttled periods, %d hook events, %d runs", ct.ThrottledPeriods, ct.Coverage.ThrottleEvents, ct.Runs)
	}
	// The hooks see at least the throttles cpu.stat counts (self-check).
	if ct.Coverage.ThrottleEvents < ct.ThrottledPeriods {
		t.Errorf("hooks saw %d throttles, cpu.stat counted %d periods", ct.Coverage.ThrottleEvents, ct.ThrottledPeriods)
	}
}

// Two observes of one workload at once do not disturb each other.
func TestA_ConcurrentObserve(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "conc")
	Server{NS: ns, Name: "api", Limit: "500m", Args: []string{"-cpu", "2ms"}}.deploy(t)
	Load{NS: ns, Name: "load", Args: []string{"-target", "api:80", "-rate", "60", "-conns", "4", "-always"}}.deploy(t)
	o1 := observe(t, ns, "deploy/api", 2*time.Minute)
	o2 := observe(t, ns, "deploy/api", 2*time.Minute)
	r1, r2 := o1.result(t), o2.result(t)
	p1, p2 := r1.port(t, "app", 8080, false), r2.port(t, "app", 8080, false)
	// Windows differ by the seconds between the two starts.
	if !within(float64(p1.Requests), float64(p2.Requests), 0.1) {
		t.Errorf("concurrent sessions counted %d and %d", p1.Requests, p2.Requests)
	}
	if r1.Session == r2.Session {
		t.Errorf("same session id %s", r1.Session)
	}
}

// exact checks the tool's count against the client's. A request whose window
// boundary a skipped hook run hid is left out and counted as a hook gap, so
// counted + gaps equals the truth, except that two requests lost back to back
// on one connection count as one gap: the requests left out are between gaps
// and twice that. Gaps can only come from skipped runs, so there can be no
// more of them than skipped socket hook runs.
func exact(t *testing.T, r *Report, p Port, ct Container, want int64, loads ...LoadResult) {
	t.Helper()
	if want <= 0 {
		t.Fatalf("the client completed %d requests: nothing to compare", want)
	}
	for _, l := range loads {
		if l.Errors != 0 {
			t.Errorf("client errors: %+v", l)
		}
	}
	gaps := ct.Coverage.HookGaps
	if lost := want - p.Requests; lost < gaps || lost > 2*gaps {
		t.Errorf("tool counted %d requests with %d hook gaps, want %d: %d left out", p.Requests, gaps, want, lost)
	} else if lost != gaps {
		t.Logf("exact: %d requests left out at %d hook gaps (losses back to back)", lost, gaps)
	}
	if misses := r.sockMisses(); gaps > misses {
		t.Errorf("%d hook gaps but only %d skipped socket hook runs: windows were left out with no skip", gaps, misses)
	}
	if gaps > want/100 {
		t.Errorf("%d of %d requests left out at hook gaps (over 1%%)", gaps, want)
	}
	if gaps > 0 {
		t.Logf("exact: %d counted + %d left out at hook gaps (%d skipped socket hook runs) = %d", p.Requests, gaps, r.sockMisses(), want)
	}
}
