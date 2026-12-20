// Command budget enforces the performance budgets (README, Budgets) against a real
// production binary. `make budget` runs it, and it fails the build when any budget is
// exceeded.
//
// It boots the binary, times cold start to the first ready response (the median of three
// boots), measures the bytes the first route actually transfers, and samples HTML latency.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

type budget struct {
	name  string
	got   float64
	limit float64
	unit  string
}

func main() {
	binPath := flag.String("bin", "bin/app", "production binary to measure")
	n := flag.Int("n", 2000, "requests for the latency sample")
	flag.Parse()

	if err := run(*binPath, *n); err != nil {
		fmt.Fprintln(os.Stderr, "budget:", err)
		os.Exit(1)
	}
}

func run(binPath string, n int) error {
	info, err := os.Stat(binPath)
	if err != nil {
		return fmt.Errorf("stat binary (run `make build` first): %w", err)
	}

	// Prime: some OSes (macOS) scan a newly built executable on its first launch, which
	// would be charged to cold start. An invalid config makes the app exit immediately.
	prime := exec.Command(binPath)
	prime.Env = append(os.Environ(), "APP_ENV=__prime__")
	_ = prime.Run()

	// Cold start is the median of three boots, each into an empty data directory: one
	// sample is at the mercy of whatever else the machine is doing.
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 16}}
	var boots []time.Duration
	var base string
	for i := range 3 {
		b, took, stop, err := boot(client, binPath)
		if err != nil {
			return err
		}
		boots = append(boots, took)
		if i < 2 {
			stop()
			continue
		}
		defer stop()
		base = b
	}
	slices.Sort(boots)
	coldStart := boots[1]

	js, css, html, scripts, err := firstRoute(client, base)
	if err != nil {
		return err
	}
	lazyJS, largest, err := lazyChunks(client, base, scripts)
	if err != nil {
		return err
	}
	p50, p99, err := latency(client, base+"/", n)
	if err != nil {
		return err
	}

	results := []budget{
		{"JS, first route (gzip)", float64(js) / 1024, 30, "KB"},
		{"JS, with every lazy part", float64(js+lazyJS) / 1024, 38, "KB"},
		{"JS, largest lazy part", float64(largest) / 1024, 7, "KB"},
		{"CSS, first route (gzip)", float64(css) / 1024, 10, "KB"},
		{"HTML, first route (gzip)", float64(html) / 1024, 14, "KB"},
		{"Binary size", float64(info.Size()) / (1 << 20), 30, "MB"},
		{"Cold start → ready", ms(coldStart), 50, "ms"},
		{"HTML latency p99 (local)", ms(p99), 10, "ms"},
	}

	fmt.Printf("\n  %-28s %10s %10s\n", "budget", "actual", "limit")
	failed := false
	for _, b := range results {
		mark := "\033[32m✓\033[0m"
		if b.got > b.limit {
			mark, failed = "\033[31m✗\033[0m", true
		}
		fmt.Printf("%s %-28s %8.2f%s %8.0f%s\n", mark, b.name, b.got, b.unit, b.limit, b.unit)
	}
	fmt.Printf("  (HTML latency p50 %.2fms over %d requests)\n\n", ms(p50), n)
	if failed {
		return errors.New("over budget")
	}
	return nil
}

// boot starts the binary on a free port with an empty data directory and waits
// for it to be ready.
func boot(c *http.Client, binPath string) (base string, took time.Duration, stop func(), err error) {
	addr, err := freeAddr()
	if err != nil {
		return "", 0, nil, err
	}
	dataDir, err := os.MkdirTemp("", "budget-*")
	if err != nil {
		return "", 0, nil, err
	}
	cmd := exec.Command(binPath)
	cmd.Env = append(os.Environ(), "APP_ENV=prod", "APP_ADDR="+addr, "APP_DATA_DIR="+dataDir, "APP_LOG_LEVEL=error")
	cmd.Stderr = os.Stderr
	start := time.Now()
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dataDir)
		return "", 0, nil, err
	}
	stop = func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(dataDir)
	}
	base = "http://" + addr
	took, err = waitReady(c, base+"/readyz", start)
	if err != nil {
		stop()
		return "", 0, nil, err
	}
	return base, took, stop, nil
}

func waitReady(c *http.Client, url string, start time.Time) (time.Duration, error) {
	deadline := start.Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if res, err := c.Get(url); err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusNoContent {
				return time.Since(start), nil
			}
		}
		time.Sleep(500 * time.Microsecond)
	}
	return 0, errors.New("server never became ready")
}

var (
	scriptRe = regexp.MustCompile(`<script[^>]+src="([^"]+)"|<link rel="modulepreload" href="([^"]+)"`)
	// precacheRe finds the service worker's list of assets, every lazy chunk among them.
	precacheRe = regexp.MustCompile(`self\.PRECACHE=(\[[^\]]*\])`)
	styleRe    = regexp.MustCompile(`<link[^>]+rel="stylesheet"[^>]+href="([^"]+)"|<link[^>]+href="([^"]+)"[^>]+rel="stylesheet"`)
)

// firstRoute returns the gzip-transferred bytes of the JS (scripts and preloaded
// chunks), CSS and HTML a cold visit to / downloads, and the scripts' URLs.
func firstRoute(c *http.Client, base string) (js, css, html int, scripts map[string]bool, err error) {
	page, n, err := fetch(c, base+"/", true)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	html = n
	scripts = map[string]bool{}
	for _, m := range scriptRe.FindAllStringSubmatch(page, -1) {
		u := m[1] + m[2]
		_, sz, err := fetch(c, base+u, false)
		if err != nil {
			return 0, 0, 0, nil, err
		}
		js += sz
		scripts[u] = true
	}
	for _, m := range styleRe.FindAllStringSubmatch(page, -1) {
		_, sz, err := fetch(c, base+m[1]+m[2], false)
		if err != nil {
			return 0, 0, 0, nil, err
		}
		css += sz
	}
	return js, css, html, scripts, nil
}

// lazyChunks returns the gzip-transferred bytes of every built script the first
// route didn't load, the parts a page loads when it needs them (web/lib/lazy.ts),
// and of the largest.
func lazyChunks(c *http.Client, base string, loaded map[string]bool) (total, largest int, err error) {
	sw, _, err := fetch(c, base+"/sw.js", true)
	if err != nil {
		return 0, 0, err
	}
	m := precacheRe.FindStringSubmatch(sw)
	if m == nil {
		return 0, 0, errors.New("sw.js has no precache list")
	}
	var urls []string
	if err := json.Unmarshal([]byte(m[1]), &urls); err != nil {
		return 0, 0, err
	}
	for _, u := range urls {
		if loaded[u] || !strings.HasPrefix(u, "/static/media/") || !strings.HasSuffix(u, ".js") {
			continue
		}
		_, sz, err := fetch(c, base+u, false)
		if err != nil {
			return 0, 0, err
		}
		total += sz
		largest = max(largest, sz)
	}
	return total, largest, nil
}

// fetch requests url with gzip and returns the transferred size. With decode it also
// returns the body re-fetched as identity (for parsing).
func fetch(c *http.Client, url string, decode bool) (string, int, error) {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Sec-Fetch-Dest", "document")
	res, err := c.Do(req)
	if err != nil {
		return "", 0, err
	}
	b, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil {
		return "", 0, err
	}
	if res.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("GET %s: %s", url, res.Status)
	}
	if !decode {
		return "", len(b), nil
	}
	req2, _ := http.NewRequest(http.MethodGet, url, nil)
	req2.Header.Set("Accept-Encoding", "identity")
	res2, err := c.Do(req2)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = res2.Body.Close() }()
	plain, err := io.ReadAll(res2.Body)
	return string(plain), len(b), err
}

func latency(c *http.Client, url string, n int) (p50, p99 time.Duration, err error) {
	const workers = 4
	durs := make([]time.Duration, 0, n)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var firstErr error
	jobs := make(chan struct{}, n)
	for range n {
		jobs <- struct{}{}
	}
	close(jobs)
	for range workers {
		wg.Go(func() {
			for range jobs {
				t := time.Now()
				res, err := c.Get(url)
				if err == nil {
					_, _ = io.Copy(io.Discard, res.Body)
					_ = res.Body.Close()
				}
				d := time.Since(t)
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = err
				}
				durs = append(durs, d)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return 0, 0, firstErr
	}
	slices.Sort(durs)
	return durs[len(durs)/2], durs[len(durs)*99/100], nil
}

func freeAddr() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String(), nil
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
