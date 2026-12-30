// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

// Command ktwl is the end-to-end test workload: an HTTP/1.1 server whose CPU
// cost per request is exact, and a load generator that counts every request it
// completes inside a window the test sets, so the probe's counts can be
// compared with the truth.
//
//	ktwl serve [flags]          the server
//	ktwl load [flags]           the load generator, idle until told to run
//	ktwl ctl run <from> <to>    tell the local load generator to run (unix ms)
//	ktwl ctl report             wait for the run to end and print its result
//	ktwl ctl ping               exit 0 once the control server listens
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: ktwl serve|load|ctl ...")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "load":
		err = load(os.Args[2:])
	case "ctl":
		err = ctl(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ktwl:", err)
		os.Exit(1)
	}
}

// burn spins on this thread until it has used d of CPU time, so the cost of a
// request does not depend on throttling or on other threads.
func burn(d time.Duration) {
	if d <= 0 {
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts)
	end := ts.Nano() + d.Nanoseconds()
	for {
		for i := 0; i < 2000; i++ {
		}
		_ = unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts)
		if ts.Nano() >= end {
			return
		}
	}
}

func durParam(r *http.Request, name string, def time.Duration) time.Duration {
	if v := r.URL.Query().Get(name); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	ports := fs.String("ports", "8080", "comma-separated ports; suffix :tls for TLS (8443:tls)")
	cpu := fs.Duration("cpu", 5*time.Millisecond, "CPU time per request")
	sleep := fs.Duration("sleep", 0, "wait per request after the CPU work (I/O)")
	burstEvery := fs.Duration("burst-every", 0, "start a background CPU burst this often")
	burstCPU := fs.Duration("burst-cpu", 0, "CPU time of each burst thread")
	burstThreads := fs.Int("burst-threads", 2, "threads per burst")
	deferAccept := fs.Int("defer-accept", 0, "TCP_DEFER_ACCEPT seconds (0: off)")
	tfo := fs.Int("tfo", 0, "TCP_FASTOPEN queue length (0: off)")
	_ = fs.Parse(args)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("/close", func(w http.ResponseWriter, r *http.Request) {
		// Read the request, then close the connection without a response.
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = c.Close()
		}
	})
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		// Server-sent heartbeats: one chunk every "every" for "for".
		every, total := durParam(r, "every", 5*time.Second), durParam(r, "for", 60*time.Second)
		f, _ := w.(http.Flusher)
		for end := time.Now().Add(total); time.Now().Before(end); time.Sleep(every) {
			_, _ = io.WriteString(w, "data: tick\n\n")
			if f != nil {
				f.Flush()
			}
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		burn(durParam(r, "cpu", *cpu))
		if d := durParam(r, "sleep", *sleep); d > 0 {
			time.Sleep(d)
		}
		// split: write the headers and a first part, wait, then the rest (a
		// response in two sends). close: end the connection after it.
		// size: the body length, sent in many writes when large.
		if r.URL.Query().Get("close") == "1" {
			w.Header().Set("Connection", "close")
		}
		if d := durParam(r, "split", 0); d > 0 {
			_, _ = io.WriteString(w, "part1\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(d)
		}
		if n, err := strconv.Atoi(r.URL.Query().Get("size")); err == nil && n > 0 {
			_, _ = w.Write(bytes.Repeat([]byte{'x'}, n))
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	if *burstEvery > 0 {
		go func() {
			for range time.Tick(*burstEvery) {
				for i := 0; i < *burstThreads; i++ {
					go burn(*burstCPU)
				}
			}
		}()
	}

	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			if *deferAccept > 0 {
				serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_DEFER_ACCEPT, *deferAccept)
			}
			if serr == nil && *tfo > 0 {
				serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_FASTOPEN, *tfo)
			}
		})
		return errors.Join(err, serr)
	}}
	errc := make(chan error, 1)
	for _, p := range strings.Split(*ports, ",") {
		port, useTLS := strings.CutSuffix(p, ":tls")
		ln, err := lc.Listen(context.Background(), "tcp", ":"+port)
		if err != nil {
			return err
		}
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Hour}
		if useTLS {
			cert, err := selfSigned()
			if err != nil {
				return err
			}
			ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}})
		}
		go func() { errc <- srv.Serve(ln) }()
	}
	fmt.Fprintf(os.Stderr, "serving on %s (GOMAXPROCS %d)\n", *ports, runtime.GOMAXPROCS(0))
	return <-errc
}

func selfSigned() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ktwl"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), DNSNames: []string{"ktwl"}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// Result is what a load run reports.
type Result struct {
	Requests int64   `json:"requests"` // completed with a 200 inside the window
	Errors   int64   `json:"errors"`
	Conns    int64   `json:"conns"` // connections opened
	Dropped  int64   `json:"dropped"`
	P50Ns    float64 `json:"p50Ns"`
	P99Ns    float64 `json:"p99Ns"`
	FromMs   int64   `json:"fromMs"`
	ToMs     int64   `json:"toMs"`
}

type run struct {
	from, to time.Time
	done     chan struct{}
	mu       sync.Mutex
	lat      []float64
	reqs     atomic.Int64
	errs     atomic.Int64
	conns    atomic.Int64
	dropped  atomic.Int64
}

func (r *run) record(d time.Duration, n int) {
	r.reqs.Add(int64(n))
	r.mu.Lock()
	for i := 0; i < n; i++ {
		r.lat = append(r.lat, float64(d.Nanoseconds()))
	}
	r.mu.Unlock()
}

func (r *run) result() Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	sort.Float64s(r.lat)
	q := func(p float64) float64 {
		if len(r.lat) == 0 {
			return 0
		}
		return r.lat[int(math.Ceil(p*float64(len(r.lat))))-1]
	}
	return Result{Requests: r.reqs.Load(), Errors: r.errs.Load(), Conns: r.conns.Load(), Dropped: r.dropped.Load(),
		P50Ns: q(0.50), P99Ns: q(0.99), FromMs: r.from.UnixMilli(), ToMs: r.to.UnixMilli()}
}

type loader struct {
	target, path, host string
	rate               float64
	conns, pipeline    int
	newConn, useTLS    bool
	tfo                bool
	dialEarly          bool
	perConn            bool
	timeout            time.Duration

	mu   sync.Mutex
	cur  *run
	idle []net.Conn // dialed early, waiting for the run
}

func load(args []string) error {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	l := &loader{}
	fs.StringVar(&l.target, "target", "", "host:port")
	fs.StringVar(&l.path, "path", "/", "request path")
	fs.Float64Var(&l.rate, "rate", 100, "requests per second, all connections together (Poisson)")
	fs.IntVar(&l.conns, "conns", 8, "keep-alive connections, or the most concurrent requests with -new-conn")
	fs.IntVar(&l.pipeline, "pipeline", 1, "requests written at once per send (HTTP pipelining)")
	fs.BoolVar(&l.newConn, "new-conn", false, "one connection per request")
	fs.BoolVar(&l.perConn, "per-conn", false, "each connection gets rate/conns on its own, and drops what its server can't take: "+
		"a faster server gets no more, and no backlog builds up")
	fs.BoolVar(&l.useTLS, "tls", false, "TLS")
	fs.BoolVar(&l.tfo, "tfo", false, "TCP Fast Open (TCP_FASTOPEN_CONNECT)")
	fs.BoolVar(&l.dialEarly, "dial-early", false, "open the keep-alive connections at start and keep them idle until the run")
	fs.DurationVar(&l.timeout, "timeout", 30*time.Second, "per-request timeout")
	always := fs.Bool("always", false, "run continuously from start (background load), no control")
	_ = fs.Parse(args)
	if l.target == "" {
		return errors.New("-target is required")
	}
	if l.rate <= 0 || l.conns <= 0 || l.pipeline <= 0 {
		return errors.New("-rate, -conns and -pipeline must be positive")
	}
	l.host, _, _ = net.SplitHostPort(l.target)
	if l.dialEarly && !l.newConn {
		for i := 0; i < l.conns; {
			c, err := l.dial()
			if err != nil {
				fmt.Fprintln(os.Stderr, "dial:", err)
				time.Sleep(time.Second)
				continue
			}
			l.idle = append(l.idle, c)
			i++
		}
		fmt.Fprintf(os.Stderr, "%d connections open and idle\n", l.conns)
	}
	if *always {
		for {
			r := &run{from: time.Now(), to: time.Now().Add(24 * time.Hour), done: make(chan struct{})}
			l.execute(r)
		}
	}
	http.HandleFunc("/run", func(w http.ResponseWriter, req *http.Request) {
		from, _ := strconv.ParseInt(req.URL.Query().Get("from"), 10, 64)
		to, _ := strconv.ParseInt(req.URL.Query().Get("to"), 10, 64)
		r := &run{from: time.UnixMilli(from), to: time.UnixMilli(to), done: make(chan struct{})}
		l.mu.Lock()
		if l.cur != nil {
			select {
			case <-l.cur.done:
			default:
				l.mu.Unlock()
				http.Error(w, "a run is in progress", http.StatusConflict)
				return
			}
		}
		l.cur = r
		l.mu.Unlock()
		go l.execute(r)
		_, _ = io.WriteString(w, "ok\n")
	})
	// The load pod's startup probe. The control server starts only after
	// -dial-early opened every connection, so a test that waits for the pod
	// to start never calls /run before.
	http.HandleFunc("/ping", func(w http.ResponseWriter, req *http.Request) { _, _ = io.WriteString(w, "ok") })
	http.HandleFunc("/report", func(w http.ResponseWriter, req *http.Request) {
		l.mu.Lock()
		r := l.cur
		l.mu.Unlock()
		if r == nil {
			http.Error(w, "no run", http.StatusNotFound)
			return
		}
		<-r.done
		_ = json.NewEncoder(w).Encode(r.result())
	})
	fmt.Fprintln(os.Stderr, "load generator idle, control on 127.0.0.1:9000")
	return http.ListenAndServe("127.0.0.1:9000", nil)
}

func (l *loader) dial() (net.Conn, error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	if l.tfo {
		d.Control = func(_, _ string, c syscall.RawConn) error {
			var serr error
			err := c.Control(func(fd uintptr) {
				serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_FASTOPEN_CONNECT, 1)
			})
			return errors.Join(err, serr)
		}
	}
	c, err := d.Dial("tcp", l.target)
	if err != nil {
		return nil, err
	}
	if l.useTLS {
		tc := tls.Client(c, &tls.Config{InsecureSkipVerify: true, ServerName: "ktwl"}) //nolint:gosec // test cert
		if err := tc.Handshake(); err != nil {
			_ = c.Close()
			return nil, err
		}
		return tc, nil
	}
	return c, nil
}

// execute sends requests at Poisson times between r.from and r.to. Every
// request is sent inside the window; the run ends when all have finished.
func (l *loader) execute(r *run) {
	defer close(r.done)
	time.Sleep(time.Until(r.from))
	if l.perConn {
		l.executePerConn(r)
		return
	}
	tokens := make(chan struct{}, 100000)
	var wg sync.WaitGroup
	workers := l.conns
	for i := 0; i < workers; i++ {
		var early net.Conn
		l.mu.Lock()
		if len(l.idle) > 0 {
			early, l.idle = l.idle[0], l.idle[1:]
		}
		l.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			l.worker(r, tokens, early)
		}()
	}
	rng := mrand.New(mrand.NewPCG(uint64(time.Now().UnixNano()), 1))
	next := time.Now()
	for {
		next = next.Add(time.Duration(rng.ExpFloat64() / l.rate * float64(time.Second)))
		if !next.Before(r.to) {
			break
		}
		time.Sleep(time.Until(next))
		select {
		case tokens <- struct{}{}:
		default:
			r.dropped.Add(1)
		}
	}
	close(tokens)
	wg.Wait()
}

// executePerConn gives each connection its own Poisson stream at
// rate/conns with room for one waiting token; the rest are dropped.
func (l *loader) executePerConn(r *run) {
	var wg sync.WaitGroup
	for i := 0; i < l.conns; i++ {
		var early net.Conn
		l.mu.Lock()
		if len(l.idle) > 0 {
			early, l.idle = l.idle[0], l.idle[1:]
		}
		l.mu.Unlock()
		tokens := make(chan struct{}, 1)
		wg.Add(2)
		go func() {
			defer wg.Done()
			l.worker(r, tokens, early)
		}()
		go func(seed uint64) {
			defer wg.Done()
			defer close(tokens)
			rng := mrand.New(mrand.NewPCG(seed, 1))
			rate := l.rate / float64(l.conns)
			next := time.Now()
			for {
				next = next.Add(time.Duration(rng.ExpFloat64() / rate * float64(time.Second)))
				if !next.Before(r.to) {
					return
				}
				time.Sleep(time.Until(next))
				select {
				case tokens <- struct{}{}:
				default:
					r.dropped.Add(1)
				}
			}
		}(uint64(time.Now().UnixNano()) + uint64(i))
	}
	wg.Wait()
}

func (l *loader) worker(r *run, tokens <-chan struct{}, c net.Conn) {
	var br *bufio.Reader
	if c != nil {
		br = bufio.NewReader(c)
	}
	defer func() {
		if c != nil && !l.dialEarly {
			_ = c.Close()
		}
		if c != nil && l.dialEarly {
			l.mu.Lock()
			l.idle = append(l.idle, c) // keep it for the next run
			l.mu.Unlock()
		}
	}()
	req := strings.Repeat(fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", l.path, l.host), l.pipeline)
	for range tokens {
		// A token taken after the window (a backlog behind a slow server)
		// is not sent: every request starts inside the window.
		if !time.Now().Before(r.to) {
			r.dropped.Add(1)
			continue
		}
		if c == nil || l.newConn {
			if c != nil {
				_ = c.Close()
			}
			var err error
			if c, err = l.dial(); err != nil {
				r.errs.Add(1)
				c = nil
				continue
			}
			r.conns.Add(1)
			br = bufio.NewReader(c)
		}
		_ = c.SetDeadline(time.Now().Add(l.timeout))
		t := time.Now()
		ok := true
		if _, err := io.WriteString(c, req); err != nil {
			ok = false
		}
		for i := 0; ok && i < l.pipeline; i++ {
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				ok = false
				break
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			ok = resp.StatusCode == 200
		}
		if !ok {
			r.errs.Add(1)
			_ = c.Close()
			c = nil
			continue
		}
		r.record(time.Since(t), l.pipeline)
	}
}

func ctl(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: ktwl ctl run <fromMs> <toMs> | report | ping")
	}
	var url string
	switch args[0] {
	case "run":
		if len(args) != 3 {
			return errors.New("usage: ktwl ctl run <fromMs> <toMs>")
		}
		url = fmt.Sprintf("http://127.0.0.1:9000/run?from=%s&to=%s", args[1], args[2])
	case "report":
		url = "http://127.0.0.1:9000/report"
	case "ping":
		url = "http://127.0.0.1:9000/ping"
	default:
		return fmt.Errorf("unknown ctl %q", args[0])
	}
	timeout := 30 * time.Minute // a run blocks until it ends
	if args[0] == "ping" {
		timeout = 3 * time.Second
	}
	resp, err := (&http.Client{Timeout: timeout}).Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: %s", resp.Status, b)
	}
	_, err = os.Stdout.Write(b)
	return err
}
