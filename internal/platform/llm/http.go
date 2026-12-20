package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net"
	"net/http"
	"strings"
	"time"
)

// Client is the HTTP client adapters share: no overall timeout (replies stream for
// as long as they take, bounded by the request's context), but bounded dials and
// TLS handshakes so a dead endpoint fails fast.
var Client = &http.Client{Transport: &http.Transport{
	Proxy:               http.ProxyFromEnvironment,
	DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	TLSHandshakeTimeout: 10 * time.Second,
	MaxIdleConnsPerHost: 8,
	IdleConnTimeout:     90 * time.Second,
	ForceAttemptHTTP2:   true,
}}

// Post sends a JSON body and returns the response if it's a 2xx, else an *Error
// that carries the endpoint's own message.
func Post(ctx context.Context, ep Endpoint, url string, headers map[string]string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, &Error{Endpoint: ep.Name, Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for k, v := range ep.Headers {
		req.Header.Set(k, v)
	}
	resp, err := Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &Error{Endpoint: ep.Name, Message: "can't reach " + ep.URL + ": " + rootCause(err), Retryable: true}
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	return nil, &Error{
		Endpoint:  ep.Name,
		Status:    resp.StatusCode,
		Message:   errorMessage(raw, resp.Status),
		Retryable: resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500,
	}
}

// errorMessage finds the human part of an error body in the shapes servers use:
// {"error":{"message":…}}, {"error":"…"}, {"message":…}, or plain text.
func errorMessage(raw []byte, status string) string {
	var v struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(raw, &v) == nil {
		var nested struct {
			Message string `json:"message"`
		}
		var flat string
		switch {
		case json.Unmarshal(v.Error, &nested) == nil && nested.Message != "":
			return nested.Message
		case json.Unmarshal(v.Error, &flat) == nil && flat != "":
			return flat
		case v.Message != "":
			return v.Message
		}
	}
	if s := strings.TrimSpace(string(raw)); s != "" && len(s) < 300 {
		return s
	}
	return status
}

func rootCause(err error) string {
	for {
		u := errors.Unwrap(err)
		if u == nil {
			return err.Error()
		}
		err = u
	}
}

// Event is one server-sent event.
type Event struct {
	Name string // the event: field ("" for unnamed)
	Data string
}

// Events reads server-sent events from a response body until it ends. It closes
// the body when done.
func Events(ep Endpoint, body io.ReadCloser) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		defer func() { _ = body.Close() }()
		sc := bufio.NewScanner(body)
		sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
		var ev Event
		var data []string
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if len(data) > 0 {
					ev.Data = strings.Join(data, "\n")
					if !yield(ev, nil) {
						return
					}
				}
				ev, data = Event{}, nil
				continue
			}
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				ev.Name = value
			case "data":
				data = append(data, value)
			}
		}
		if err := sc.Err(); err != nil {
			yield(Event{}, &Error{Endpoint: ep.Name, Message: "stream broke: " + rootCause(err), Retryable: true})
			return
		}
		if len(data) > 0 {
			ev.Data = strings.Join(data, "\n")
			yield(ev, nil)
		}
	}
}
