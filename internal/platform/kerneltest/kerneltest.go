// Package kerneltest runs a real kernel (embedded NATS, SQLite, HTTP) in a temp dir
// for end-to-end module tests:
//
//	h := kerneltest.Start(t, example.Module())
//	res := h.Do(t, "example.create.v1", map[string]any{"title": "hi"})
//	s := h.Stream(t, "", "", "example.notes")
//	msg := s.Next(t)
//
// Each Client has its own cookie jar, so a test can play several signed-in users
// (see auth/authtest). The Harness methods use a default client.
package kerneltest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/config"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
)

// Harness is a running kernel.
type Harness struct {
	K   *kernel.Kernel
	URL string
	Dir string

	cancel context.CancelFunc
	done   chan error
	def    *Client
	tr     *http.Transport // every client's, so Stop can close their idle connections
}

// Options configure a harness.
type Options struct {
	Dir string            // data directory; empty = a fresh temp dir
	Env map[string]string // extra APP_* settings
}

// Start boots a kernel with mods in a fresh data directory and stops it at test end.
func Start(t testing.TB, mods ...kernel.Module) *Harness {
	t.Helper()
	return StartWith(t, Options{}, mods...)
}

// StartIn boots a kernel over an existing data directory (to test restarts).
func StartIn(t testing.TB, dir string, mods ...kernel.Module) *Harness {
	t.Helper()
	return StartWith(t, Options{Dir: dir}, mods...)
}

// StartWith boots a kernel with options.
func StartWith(t testing.TB, o Options, mods ...kernel.Module) *Harness {
	t.Helper()
	h := launch(t, o, "test", mods)
	h.waitReady(t, 10*time.Second)
	return h
}

// Cluster boots n kernels whose embedded NATS servers form one cluster, with
// JetStream replicated across them (R3, or n if fewer): n nodes of one app, each
// with its own SQLite and HTTP listener. mods returns node i's modules (a fresh
// set per node). Clients may move between nodes with Client.On.
func Cluster(t testing.TB, n int, mods func(node int) []kernel.Module) []*Harness {
	t.Helper()
	routes := make([]string, n)
	for i := range routes {
		routes[i] = freeAddr(t)
	}
	hs := make([]*Harness, n)
	for i := range hs {
		hs[i] = launch(t, Options{Env: map[string]string{
			"APP_NATS_CLUSTER":        routes[i],
			"APP_NATS_ROUTES":         strings.Join(routes, ","),
			"APP_NATS_CLUSTER_SECRET": "test",
		}}, "node-"+strconv.Itoa(i), mods(i))
	}
	t.Cleanup(func() { // together: one by one, the last ones wait on a lost quorum
		var wg sync.WaitGroup
		for _, h := range hs {
			wg.Go(func() { h.Stop(t) })
		}
		wg.Wait()
	})
	for _, h := range hs {
		h.waitReady(t, 60*time.Second) // they come up together
	}
	return hs
}

func freeAddr(t testing.TB) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

// launch starts a kernel serving in the background; waitReady waits for it.
func launch(t testing.TB, o Options, node string, mods []kernel.Module) *Harness {
	t.Helper()
	dir := o.Dir
	if dir == "" {
		dir = t.TempDir()
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// localhost, not the IP: browsers and WebAuthn need a domain.
	base := "http://localhost:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	cfg, err := config.LoadFrom(func(k string) string {
		if v, ok := o.Env[k]; ok {
			return v
		}
		switch k {
		case "APP_PUBLIC_URL":
			return base
		case "APP_ENV":
			return "test"
		case "APP_DATA_DIR":
			return dir
		case "APP_LOG_LEVEL":
			return "error"
		case "APP_NODE":
			return node
		}
		return ""
	})
	if err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	k, err := kernel.New(cfg, mods...)
	if err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &Harness{K: k, URL: base, Dir: dir, cancel: cancel, done: make(chan error, 1), tr: http.DefaultTransport.(*http.Transport).Clone()}
	h.def = h.NewClient()
	go func() { h.done <- k.ServeListener(ctx, ln) }()
	t.Cleanup(func() { h.Stop(t) })
	return h
}

func (h *Harness) waitReady(t testing.TB, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		select {
		case err := <-h.done: // it gave up
			h.cancel = nil
			t.Fatalf("kernel failed to start: %v", err)
		default:
		}
		resp, err := h.get(t, "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusNoContent {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("kernel not ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Stop shuts the kernel down (idempotent).
func (h *Harness) Stop(t testing.TB) {
	if h.cancel == nil {
		return
	}
	// A connection the client dialled but never used (it lost a dial race) is new to
	// the server, which waits 5 s before counting it idle and shutting down.
	h.tr.CloseIdleConnections()
	h.cancel()
	h.cancel = nil
	select {
	case err := <-h.done:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Error("kernel did not stop")
	}
}

func (h *Harness) get(t testing.TB, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.URL+path, nil)
	if err != nil {
		return nil, err
	}
	return probe.Do(req)
}

var probe = &http.Client{Timeout: 5 * time.Second}

// Client is one browser: a cookie jar, and redirects are reported, not followed.
type Client struct {
	H    *Harness
	HTTP *http.Client
}

// NewClient returns a client with an empty cookie jar.
func (h *Harness) NewClient() *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{H: h, HTTP: &http.Client{
		Jar:           jar,
		Transport:     h.tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// On returns this client (the same cookies, so the same session) talking to
// another node of a cluster.
func (c *Client) On(h *Harness) *Client { return &Client{H: h, HTTP: c.HTTP} }

// Client returns the harness's default client.
func (h *Harness) Client() *Client { return h.def }

// Do posts a JSON action with the default client.
func (h *Harness) Do(t testing.TB, name string, payload any, key ...string) Result {
	t.Helper()
	return h.def.Do(t, name, payload, key...)
}

// MustDo is Do that fails the test on a non-200.
func (h *Harness) MustDo(t testing.TB, name string, payload any) Result {
	t.Helper()
	return h.def.MustDo(t, name, payload)
}

// Form posts an action form with the default client.
func (h *Harness) Form(t testing.TB, name string, form url.Values, headers ...string) *http.Response {
	t.Helper()
	return h.def.Form(t, name, form, headers...)
}

// Page GETs a path with the default client.
func (h *Harness) Page(t testing.TB, path string) (int, string) {
	t.Helper()
	return h.def.Page(t, path)
}

// Stream opens /stream with the default client.
func (h *Harness) Stream(t testing.TB, lastID, query string, channels ...string) *Stream {
	t.Helper()
	return h.def.Stream(t, lastID, query, channels...)
}

// Result is a JSON action response.
type Result struct {
	Status    int
	ActionID  string          `json:"action_id"`
	Seq       uint64          `json:"seq"`
	Duplicate bool            `json:"duplicate"`
	Error     json.RawMessage `json:"error"`
}

// Do posts a JSON action. key may be "" for a fresh one.
func (c *Client) Do(t testing.TB, name string, payload any, key ...string) Result {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, c.H.URL+"/a/"+name, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if len(key) > 0 && key[0] != "" {
		req.Header.Set("Idempotency-Key", key[0])
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var r Result
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatal(err)
	}
	r.Status = resp.StatusCode
	return r
}

// MustDo is Do that fails the test on a non-200.
func (c *Client) MustDo(t testing.TB, name string, payload any) Result {
	t.Helper()
	r := c.Do(t, name, payload)
	if r.Status != http.StatusOK {
		t.Fatalf("%s: %d %s", name, r.Status, r.Error)
	}
	return r
}

// Form posts an action form the way a browser without JavaScript does.
func (c *Client) Form(t testing.TB, name string, form url.Values, headers ...string) *http.Response {
	t.Helper()
	return c.Post(t, "/a/"+name, form, headers...)
}

// Post posts form values to any path (no redirects followed). The body is closed at
// test end.
func (c *Client) Post(t testing.TB, path string, form url.Values, headers ...string) *http.Response {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, c.H.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// Part is a file in a multipart post.
type Part struct {
	Field, Name string
	Body        []byte
}

// Upload posts a multipart form (values and files) to any path, as a browser
// does for a form with a file input. The body is closed at test end.
func (c *Client) Upload(t testing.TB, path string, form url.Values, files []Part, headers ...string) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, vs := range form {
		for _, v := range vs {
			_ = mw.WriteField(k, v)
		}
	}
	for _, f := range files {
		w, err := mw.CreateFormFile(f.Field, f.Name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(f.Body)
	}
	_ = mw.Close()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, c.H.URL+path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// PostJSON posts a JSON body to any path and returns status and body.
func (c *Client) PostJSON(t testing.TB, path string, body any) (int, []byte) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, c.H.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// Get GETs a path (no redirects followed). The body is closed at test end.
func (c *Client) Get(t testing.TB, path string, headers ...string) *http.Response {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, c.H.URL+path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// Page GETs a path and returns status and body.
func (c *Client) Page(t testing.TB, path string) (int, string) {
	t.Helper()
	resp := c.Get(t, path)
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// Msg is one SSE message.
type Msg struct {
	ID    string
	Event string
	Data  string
}

// Stream is an open SSE connection.
type Stream struct {
	msgs   chan Msg
	resp   *http.Response
	cancel context.CancelFunc
}

// Close disconnects the stream (it's closed at test end anyway).
func (s *Stream) Close() {
	s.cancel()
	_ = s.resp.Body.Close()
	for range s.msgs { // until the server has seen it go
	}
}

// Stream connects to /stream. lastID sets Last-Event-ID; query adds parameters
// (e.g. "json=1&after=3").
func (c *Client) Stream(t testing.TB, lastID, query string, channels ...string) *Stream {
	t.Helper()
	q := url.Values{"ch": channels}
	u := c.H.URL + "/stream?" + q.Encode()
	if query != "" {
		u += "&" + query
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("stream: %d", resp.StatusCode)
	}
	s := &Stream{msgs: make(chan Msg, 1024), resp: resp, cancel: cancel}
	go s.read()
	t.Cleanup(func() { cancel(); _ = resp.Body.Close() })
	return s
}

func (s *Stream) read() {
	defer close(s.msgs)
	sc := bufio.NewScanner(s.resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var m Msg
	var data []string
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if len(data) > 0 || m.Event != "" || m.ID != "" {
				m.Data = strings.Join(data, "\n")
				s.msgs <- m
			}
			m, data = Msg{}, nil
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			m.ID = value
		case "event":
			m.Event = value
		case "data":
			data = append(data, value)
		}
	}
}

// Next returns the next message that carries data (skipping the open event and
// id-only heartbeats).
func (s *Stream) Next(t testing.TB) Msg {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m, ok := <-s.msgs:
			if !ok {
				t.Fatal("stream closed")
			}
			if m.Event == "stream.open" || m.Data == "" {
				continue
			}
			return m
		case <-timeout:
			t.Fatal("timed out waiting for a stream message")
		}
	}
}

// NextEvent returns the next named event other than stream.open.
func (s *Stream) NextEvent(t testing.TB) Msg {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m, ok := <-s.msgs:
			if !ok {
				t.Fatal("stream closed")
			}
			if m.Event != "" && m.Event != "stream.open" {
				return m
			}
		case <-timeout:
			t.Fatal("timed out waiting for a stream event")
		}
	}
}

// Reset waits for the server to tell this tab to reload (stream.reset) and close.
func (s *Stream) Reset(t testing.TB) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m, ok := <-s.msgs:
			if !ok {
				t.Fatal("stream closed without stream.reset")
			}
			if m.Event == "stream.reset" {
				return
			}
		case <-timeout:
			t.Fatal("timed out waiting for stream.reset")
		}
	}
}

// Quiet asserts nothing (besides heartbeats) arrives for d.
func (s *Stream) Quiet(t testing.TB, d time.Duration) {
	t.Helper()
	timeout := time.After(d)
	for {
		select {
		case m, ok := <-s.msgs:
			if !ok {
				return
			}
			if m.Event == "stream.open" || m.Data == "" {
				continue
			}
			t.Fatalf("unexpected message: %+v", m)
		case <-timeout:
			return
		}
	}
}
