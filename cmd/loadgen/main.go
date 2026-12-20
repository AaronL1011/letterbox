// Command loadgen measures what a cluster of the app carries: `make bench`.
//
// By default it starts its own cluster of bin/app (-nodes, in a temp dir; see
// internal/tools/cluster) and drives it over HTTP like browsers would, through
// the example module:
//
//  1. streams: -conns SSE streams (tabs) open, spread over the nodes, all in
//     one workspace: the most fan-out there can be (memory per stream).
//  2. fan-out: -events notes created at -rate per second, on the nodes in
//     turn; every stream must receive every one (latency from the request to
//     each tab's copy). A lost stream, write or delivery fails the run.
//  3. writes: -writers clients create notes as fast as they're answered, for
//     -duration, spread over the nodes (actions/s, and latency to a
//     read-your-writes answer).
//
// Everything runs on this machine, load generator included, so the numbers are
// a floor for real hardware, not a ceiling: the nodes share its cores, and one
// kernel's socket buffers carry both ends of every stream. -targets benchmarks running nodes
// instead (APP_ENV=test or dev, for sign-in through the dev mailbox).
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aaronl1011/letterbox/internal/tools/cluster"
)

type config struct {
	nodes    int
	bin      string
	targets  []string
	writers  int
	duration time.Duration
	conns    int
	events   int
	rate     float64
	channel  string
	verbose  bool
	gzip     bool
}

func main() {
	var c config
	var targets string
	flag.IntVar(&c.nodes, "nodes", 3, "nodes to start (with -bin)")
	flag.StringVar(&c.bin, "bin", "bin/app", "the app binary")
	flag.StringVar(&targets, "targets", "", "comma-separated origins of running nodes, instead of starting any")
	flag.IntVar(&c.writers, "writers", 64, "concurrent writers in the writes phase (0 skips it)")
	flag.DurationVar(&c.duration, "duration", 10*time.Second, "length of the writes phase")
	flag.IntVar(&c.conns, "conns", 9000, "streams to open, over all nodes")
	flag.IntVar(&c.events, "events", 100, "events to fan out")
	flag.Float64Var(&c.rate, "rate", 10, "events per second in the fan-out phase")
	// Past about 100k deliveries/s (conns × rate) on one laptop, the kernel's
	// network buffers, shared by the nodes and this generator, run out.
	flag.StringVar(&c.channel, "channel", "example.notes", "the stream channel")
	flag.BoolVar(&c.verbose, "v", false, "show the nodes' logs")
	flag.BoolVar(&c.gzip, "gzip", true, "accept gzip, as browsers do")
	flag.Parse()
	gzipStreams = c.gzip
	if targets != "" {
		c.targets = strings.Split(targets, ",")
	}
	if err := run(c); err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}

func run(c config) error {
	ctx := context.Background()
	var cl *cluster.Cluster
	if len(c.targets) == 0 {
		dir, err := os.MkdirTemp("", "loadgen-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		var log io.Writer
		if c.verbose {
			log = os.Stderr
		}
		began := time.Now()
		cl, err = cluster.Start(cluster.Options{
			Bin: c.bin, Nodes: c.nodes, Dir: dir, Log: log,
			HTTPPort:  30000 + 10*rand.IntN(300), // fresh ports: none of the last run's sockets linger
			RoutePort: 34000 + 10*rand.IntN(300),
			Env:       []string{"APP_ENV=test", "APP_RATELIMIT=off", "APP_LOG_LEVEL=warn", "APP_SHUTDOWN_TIMEOUT=5s"},
		})
		if err != nil {
			return err
		}
		defer cl.Stop(20 * time.Second)
		rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err = cl.Ready(rctx)
		cancel()
		if err != nil {
			return err
		}
		for _, n := range cl.Nodes {
			c.targets = append(c.targets, n.URL)
		}
		fmt.Printf("cluster   %d node(s) of %s up in %s (embedded NATS, JetStream R%d), on %d CPUs\n",
			c.nodes, c.bin, time.Since(began).Round(time.Millisecond), min(3, c.nodes), runtime.NumCPU())
	} else {
		fmt.Printf("cluster   %d running node(s): %s\n", len(c.targets), strings.Join(c.targets, ", "))
	}

	tr := &http.Transport{
		MaxIdleConnsPerHost: 1024, MaxConnsPerHost: 0, DisableCompression: !c.gzip,
		DialContext: (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	}
	writer, err := signIn(ctx, tr, c.targets[0], "writer@example.com", "Writes")
	if err != nil {
		return err
	}
	viewer, err := signIn(ctx, tr, c.targets[0], "viewer@example.com", "Fan-out")
	if err != nil {
		return err
	}

	// Fan-out first, so its memory baseline is a fresh node.
	var ferr error
	if c.conns > 0 {
		rss := func() []int64 {
			if cl == nil {
				return nil
			}
			out := make([]int64, len(cl.Nodes))
			for i, n := range cl.Nodes {
				out[i], _ = n.RSS()
			}
			return out
		}
		ferr = fanout(ctx, c, viewer, rss)
	}
	if c.writers > 0 {
		writes(ctx, c, writer)
	}
	return ferr
}

// client is a signed-in user (a cookie jar valid on every node).
type client struct {
	http *http.Client
	tr   *http.Transport
}

var linkRe = regexp.MustCompile(`https?://\S+?/auth/magic\?t=([A-Za-z0-9_-]+)`)

// signIn goes through the magic-link flow with the dev mailbox, then creates a
// workspace.
func signIn(ctx context.Context, tr *http.Transport, origin, email, workspace string) (*client, error) {
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Transport: tr, Jar: jar, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c := &client{http: hc, tr: tr}
	if _, err := c.form(ctx, origin+"/auth/magic", url.Values{"email": {email}}, http.StatusOK); err != nil {
		return nil, fmt.Errorf("sign in: %w", err)
	}
	var token string
	for range 100 {
		resp, err := c.get(ctx, origin+"/_dev/mail?format=json&to="+url.QueryEscape(email))
		if err != nil {
			return nil, fmt.Errorf("dev mailbox (is APP_ENV test or dev?): %w", err)
		}
		var msgs []struct{ Text string }
		err = json.NewDecoder(resp.Body).Decode(&msgs)
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("dev mailbox (is APP_ENV test or dev?): %w", err)
		}
		if len(msgs) > 0 {
			if m := linkRe.FindStringSubmatch(msgs[0].Text); m != nil {
				token = m[1]
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if token == "" {
		return nil, errors.New("sign in: no magic link in the dev mailbox")
	}
	if _, err := c.form(ctx, origin+"/auth/magic/confirm", url.Values{"t": {token}}, http.StatusSeeOther); err != nil {
		return nil, fmt.Errorf("sign in: %w", err)
	}
	if _, err := c.form(ctx, origin+"/workspaces", url.Values{"name": {workspace}, "next": {"/"}}, http.StatusSeeOther); err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}
	return c, nil
}

func (c *client) get(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	return c.http.Do(req)
}

func (c *client) form(ctx context.Context, u string, v url.Values, want int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(v.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		return nil, fmt.Errorf("POST %s: %d %s", u, resp.StatusCode, bytes.TrimSpace(b))
	}
	return b, nil
}

// do posts a JSON action and waits for its read-your-writes answer.
func (c *client) do(ctx context.Context, origin, action string, payload any) error {
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/a/"+action, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %d %s", action, resp.StatusCode, bytes.TrimSpace(b))
	}
	return nil
}

func writes(ctx context.Context, c config, w *client) {
	var (
		mu   sync.Mutex
		lats []time.Duration
		errs atomic.Int64
		last atomic.Value
		n    atomic.Uint64
	)
	end := time.Now().Add(c.duration)
	var wg sync.WaitGroup
	for i := range c.writers {
		wg.Go(func() {
			var mine []time.Duration
			for j := 0; time.Now().Before(end); j++ {
				origin := c.targets[int(n.Add(1))%len(c.targets)]
				t0 := time.Now()
				err := w.do(ctx, origin, "example.create.v1", map[string]any{"title": "w" + strconv.Itoa(i) + "-" + strconv.Itoa(j)})
				if err != nil {
					errs.Add(1)
					last.Store(err.Error())
					continue
				}
				mine = append(mine, time.Since(t0))
			}
			mu.Lock()
			lats = append(lats, mine...)
			mu.Unlock()
		})
	}
	wg.Wait()
	fmt.Printf("writes    %d writers for %s: %.0f actions/s, latency %s, %d errors\n",
		c.writers, c.duration, float64(len(lats))/c.duration.Seconds(), dist(lats), errs.Load())
	if e, ok := last.Load().(string); ok {
		fmt.Printf("          last error: %s\n", e)
	}
}

// marker tags fan-out events in their titles: zq<n>zq.
var markerOpen = []byte("zq")

func fanout(ctx context.Context, c config, v *client, rss func() []int64) (err error) {
	sent := make([]atomic.Int64, c.events) // unix nanos each event was requested
	type tab struct {
		got []int64 // per event: arrival unix nanos (0 = not yet)
	}
	tabs := make([]*tab, c.conns)
	before := rss()

	// Open the streams, at most 256 being set up at once.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		opened, failed atomic.Int64
		received       atomic.Int64
		firstErr       atomic.Value
		setup          = make(chan struct{}, 32) // the nodes' listen backlogs are short (somaxconn)
		dropped        atomic.Int64
		bodies         = make(chan io.Closer, c.conns)
		ending         atomic.Bool
		size           atomic.Int64 // bytes of the first event's data line
		writeErr       atomic.Value
		wg             sync.WaitGroup
	)
	began := time.Now()
	var ready sync.WaitGroup
	for i := range c.conns {
		t := &tab{got: make([]int64, c.events)}
		tabs[i] = t
		origin := c.targets[i%len(c.targets)]
		setup <- struct{}{}
		ready.Add(1)
		wg.Go(func() {
			ok := false
			done := func() {
				if !ok {
					ok = true
					<-setup
					ready.Done()
				}
			}
			defer done()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/stream?ch="+url.QueryEscape(c.channel), nil)
			req.Header.Set("Accept", "text/event-stream")
			resp, err := streamTransport(i / len(c.targets)).RoundTrip(withCookies(req, v.http.Jar))
			if err != nil || resp.StatusCode != http.StatusOK {
				failed.Add(1)
				if err == nil {
					err = fmt.Errorf("status %d", resp.StatusCode)
					_ = resp.Body.Close()
				}
				firstErr.CompareAndSwap(nil, err.Error())
				return
			}
			bodies <- resp.Body
			r := bufio.NewReaderSize(resp.Body, 4096)
			for {
				line, err := r.ReadSlice('\n')
				if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
					if !ending.Load() {
						dropped.Add(1)
						firstErr.CompareAndSwap(nil, "stream ended: "+err.Error())
					}
					return
				}
				if bytes.HasPrefix(line, []byte("event: stream.reset")) {
					dropped.Add(1)
					firstErr.CompareAndSwap(nil, "stream reset by the server")
					return
				}
				if !ok && bytes.HasPrefix(line, []byte("event: stream.open")) {
					opened.Add(1)
					done()
					continue
				}
				if !bytes.HasPrefix(line, []byte("data:")) {
					continue
				}
				for rest := line; ; {
					i := bytes.Index(rest, markerOpen)
					if i < 0 {
						break
					}
					rest = rest[i+2:]
					j := 0
					for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
						j++
					}
					if j == 0 || !bytes.HasPrefix(rest[j:], markerOpen) {
						continue
					}
					n, _ := strconv.Atoi(string(rest[:j]))
					if n == 0 && t == tabs[0] {
						size.Store(int64(len(line)))
					}
					if n < len(t.got) && t.got[n] == 0 {
						t.got[n] = time.Now().UnixNano()
						received.Add(1)
					}
					rest = rest[j+2:]
				}
			}
		})
	}
	ready.Wait()
	openTime := time.Since(began)
	time.Sleep(2 * time.Second) // let the nodes settle (presence, GC)
	after := rss()
	mem := ""
	if before != nil {
		var total int64
		var per []string
		for i := range after {
			d := after[i] - before[i]
			total += d
			per = append(per, fmt.Sprintf("%d MB", after[i]>>20))
		}
		mem = fmt.Sprintf("; node RSS %s (+%.1f KB per stream)", strings.Join(per, ", "), float64(total)/float64(max(1, opened.Load()))/1024)
	}
	fmt.Printf("streams   %d open in %s, %d failed%s\n", opened.Load(), openTime.Round(time.Millisecond), failed.Load(), mem)
	if e, ok := firstErr.Load().(string); ok {
		fmt.Printf("          first failure: %s\n", e)
	}
	if opened.Load() == 0 {
		return errors.New("no streams")
	}

	// Fan out: one event every 1/rate, on the nodes in turn.
	tick := time.NewTicker(time.Duration(float64(time.Second) / c.rate))
	var werr atomic.Int64
	var writes sync.WaitGroup
	for i := range c.events {
		<-tick.C
		writes.Go(func() {
			sent[i].Store(time.Now().UnixNano())
			if err := v.do(ctx, c.targets[i%len(c.targets)], "example.create.v1", map[string]any{"title": "zq" + strconv.Itoa(i) + "zq"}); err != nil {
				werr.Add(1)
				writeErr.Store(err.Error())
			}
		})
	}
	tick.Stop()
	writes.Wait()
	want := opened.Load() * int64(c.events)
	deadline := time.Now().Add(30 * time.Second)
	for received.Load() < want && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	// Close the streams (a few at a time: see closeLimited).
	ending.Store(true)
	close(bodies)
	var closers sync.WaitGroup
	for range 8 {
		closers.Go(func() {
			for b := range bodies {
				_ = b.Close()
			}
		})
	}
	closers.Wait()
	cancel()
	wg.Wait()

	lats := make([]time.Duration, 0, want)
	for _, t := range tabs {
		for i, at := range t.got {
			if at != 0 {
				lats = append(lats, time.Duration(at-sent[i].Load()))
			}
		}
	}
	if after := rss(); after != nil {
		var per []string
		for _, b := range after {
			per = append(per, fmt.Sprintf("%d MB", b>>20))
		}
		fmt.Printf("          node RSS after: %s\n", strings.Join(per, ", "))
	}
	defer func() {
		if received.Load() < want || failed.Load() > 0 || werr.Load() > 0 {
			err = errors.Join(err, errors.New("lost streams, writes or deliveries"))
		}
	}()
	fmt.Printf("fan-out   %d events (%d B each) at %.0f/s to %d streams: %d of %d deliveries (%.3f%%), latency %s, %d write errors, %d streams dropped\n",
		c.events, size.Load(), c.rate, opened.Load(), received.Load(), want, 100*float64(received.Load())/float64(max(1, want)), dist(lats), werr.Load(), dropped.Load())
	for _, v := range []*atomic.Value{&writeErr, &firstErr} {
		if e, ok := v.Load().(string); ok {
			fmt.Printf("          e.g. %s\n", e)
		}
	}
	return nil
}

func withCookies(r *http.Request, jar http.CookieJar) *http.Request {
	for _, c := range jar.Cookies(r.URL) {
		r.AddCookie(c)
	}
	return r
}

// dist formats latency percentiles.
func dist(d []time.Duration) string {
	if len(d) == 0 {
		return "n/a"
	}
	slices.Sort(d)
	p := func(q float64) time.Duration { return d[min(len(d)-1, int(q*float64(len(d))))] }
	r := func(x time.Duration) string {
		switch {
		case x < time.Millisecond:
			return fmt.Sprintf("%.2fms", float64(x)/1e6)
		default:
			return fmt.Sprintf("%.1fms", float64(x)/1e6)
		}
	}
	return fmt.Sprintf("p50 %s p90 %s p99 %s max %s", r(p(0.5)), r(p(0.9)), r(p(0.99)), r(d[len(d)-1]))
}

// streamTransport gives stream k its own connection from local port
// portBase+k. One machine has only about 16k ephemeral ports for all its
// outgoing connections (on macOS, whatever the destination), too few for tens
// of thousands of streams from one address; a port named explicitly
// (SO_REUSEADDR) can be reused towards each node.
func streamTransport(k int) http.RoundTripper {
	var local net.Addr
	if portBase+k < ephemeral {
		local = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: portBase + k}
	}
	d := &net.Dialer{
		Timeout:   10 * time.Second,
		LocalAddr: local,
		Control: func(_, _ string, rc syscall.RawConn) error {
			var serr error
			err := rc.Control(func(fd uintptr) {
				serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
				if serr == nil {
					serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEPORT, 1)
				}
			})
			return errors.Join(err, serr)
		},
	}
	return &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := d.DialContext(ctx, network, addr)
			if errors.Is(err, syscall.EADDRINUSE) { // something else listens there
				d := *d
				d.LocalAddr = nil
				conn, err = d.DialContext(ctx, network, addr)
			}
			if err != nil {
				return nil, err
			}
			_ = conn.(*net.TCPConn).SetLinger(0) // closed with a reset: no TIME_WAIT for the next run to trip on
			return closeLimited{conn}, nil
		},
		DisableCompression: !gzipStreams,
	}
}

// Streams' local ports run from portBase (varied per run) up to the ephemeral
// range; beyond that the OS picks. The nodes listen below portBase.
var portBase = 38000 + rand.IntN(1000)

const ephemeral = 49152

var gzipStreams = true

// closing bounds how many sockets close at once. On macOS a close can block in
// the kernel for a while, holding an OS thread; thousands of streams ending
// together (a node going away) would pass the per-process thread limit, and
// the Go runtime dies when it can't start one.
var closing = make(chan struct{}, 32)

type closeLimited struct{ net.Conn }

func (c closeLimited) Close() error {
	closing <- struct{}{}
	defer func() { <-closing }()
	return c.Conn.Close()
}
