package stream

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/i18n"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/tracing"
	"go.opentelemetry.io/otel/trace"
)

// Path is the SSE endpoint.
const Path = "/stream"

// MaxPlace is the longest place a stream may name (presence keys hold it).
const MaxPlace = 200

// Heartbeat keeps idle connections alive through proxies and refreshes the client's cursor.
var Heartbeat = 20 * time.Second

// Revalidate is how often an open stream re-resolves its principal. If who it
// belongs to has changed (signed out, removed, switched tenant), the tab reloads.
var Revalidate = time.Minute

// AheadTimeout is how long a connection whose cursor is ahead of this node waits for
// the node to catch up before telling the client to reload.
var AheadTimeout = 5 * time.Second

// Handler serves GET /stream?ch=<channel>[&ch=…][&after=<seq>][&json=1][&place=<place>].
//
// The resume cursor is Last-Event-ID (set by the client on reconnect) if present,
// otherwise ?after (the sequence the page was rendered at, so nothing falls between
// render and connect), and otherwise "now". The stream ends when draining closes.
// resolve (may be nil) re-checks the principal every Revalidate.
func (h *Hub) Handler(draining <-chan struct{}, resolve identity.Resolver) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, ok := identity.From(r.Context())
		if !ok || !who.InTenant() || identity.ValidTenant(who.Tenant) != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		s := sub{tenant: who.Tenant, actor: who.Actor, locale: i18n.From(r.Context()).String(), channels: parseChannels(q["ch"]), json: q.Get("json") == "1"}
		if len(s.channels) == 0 {
			http.Error(w, "no channels (?ch=…)", http.StatusBadRequest)
			return
		}
		for _, c := range s.channels {
			if !h.HasChannel(c) {
				http.Error(w, "unknown channel "+strconv.Quote(c), http.StatusBadRequest)
				return
			}
		}

		place := q.Get("place")
		if len(place) > MaxPlace {
			http.Error(w, "place too long", http.StatusBadRequest)
			return
		}

		cursor, err := startCursor(r, h)
		if err != nil {
			http.Error(w, "bad cursor", http.StatusBadRequest)
			return
		}

		rc := http.NewResponseController(w)
		hd := w.Header()
		hd.Set("Content-Type", "text/event-stream")
		hd.Set("Cache-Control", "no-store")
		hd.Set("X-Accel-Buffering", "no") // disable proxy buffering (nginx)
		w.WriteHeader(http.StatusOK)

		ctx := r.Context()
		var buf bytes.Buffer
		flush := func() error {
			if buf.Len() == 0 {
				return nil
			}
			_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
			_, err := w.Write(buf.Bytes())
			buf.Reset()
			if err == nil {
				err = rc.Flush()
			}
			return err
		}
		// The retry hint (ms) only applies when paired with data, so it rides on a
		// tiny named open event that clients may ignore.
		buf.WriteString("retry: 1000\nevent: stream.open\ndata: {\"seq\":" + strconv.FormatUint(cursor, 10) + "}\n\n")
		if flush() != nil {
			return
		}

		c, untrack := h.track(who, place, s.channels, s.locale)
		defer untrack()
		if h.OnOpen != nil {
			h.OnOpen(r.Context(), c.open())
		}
		if h.OnClose != nil {
			defer h.OnClose(context.WithoutCancel(r.Context()), c.open())
		}
		reval := time.NewTicker(Revalidate)
		defer reval.Stop()

		sent := cursor // the last id the client has seen
		var traced []*frame
		tick := time.NewTicker(Heartbeat)
		defer tick.Stop()
		for {
			frames, next, pos, changed := h.since(cursor, s)
			switch pos {
			case posBehind:
				_, floor, _, _ := h.bounds()
				if floor-cursor > MaxReplay {
					h.reset(&buf)
					_ = flush()
					return
				}
				err := h.replay(ctx, s, cursor, floor, func(f *frame) error {
					s.encode(&buf, f)
					sent = f.seq
					if buf.Len() > 64<<10 {
						return flush()
					}
					return nil
				})
				if err != nil {
					h.log.WarnContext(ctx, "replay failed", "err", err)
					h.reset(&buf)
					_ = flush()
					return
				}
				cursor = floor
				continue
			case posAhead:
				// Rendered on a node (or at a moment) further ahead. Wait for this node
				// to catch up; reset if it never does.
				wctx, cancel := context.WithTimeout(ctx, AheadTimeout)
				err := h.proj.WaitFor(wctx, cursor)
				cancel()
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					h.reset(&buf)
					_ = flush()
					return
				}
				if !h.waitHead(ctx, cursor, draining) {
					return
				}
				continue
			}

			began := time.Now()
			traced = traced[:0]
			for _, f := range frames {
				if s.encode(&buf, f) && f.trace != "" && tracing.Enabled() {
					traced = append(traced, f)
				}
				sent = f.seq
				if buf.Len() > 64<<10 {
					if flush() != nil {
						return
					}
				}
			}
			cursor = next
			if flush() != nil {
				return
			}
			for _, f := range traced {
				_, span := tracing.Start(tracing.Parent(ctx, f.trace), "sse send", trace.WithTimestamp(began),
					trace.WithSpanKind(trace.SpanKindProducer),
					trace.WithAttributes(tracing.String("actor", who.Actor), tracing.Int64("event.seq", int64(f.seq))))
				span.End()
			}

			select {
			case <-changed:
			case <-tick.C:
				// An id-only message advances the client's Last-Event-ID past events
				// it didn't need, so a reconnect doesn't rescan them.
				if sent != cursor {
					buf.WriteString("id: " + strconv.FormatUint(cursor, 10) + "\n\n")
					sent = cursor
				} else {
					buf.WriteString(": ping\n\n")
				}
				if flush() != nil {
					return
				}
			case b := <-c.push:
				buf.Write(b)
				if flush() != nil {
					return
				}
			case <-c.reset:
				h.reset(&buf)
				_ = flush()
				return
			case <-reval.C:
				if resolve == nil {
					continue
				}
				if now, err := resolve(r); err == nil && now != who {
					h.reset(&buf)
					_ = flush()
					return
				}
			case <-draining:
				return // the client reconnects (to another node, or to us after restart)
			case <-ctx.Done():
				return
			}
		}
	})
}

func (h *Hub) reset(buf *bytes.Buffer) {
	buf.WriteString("event: stream.reset\ndata: {}\n\n")
}

// bounds returns (init, floor, head, changed).
func (h *Hub) bounds() (bool, uint64, uint64, <-chan struct{}) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if !h.init {
		seq := h.proj.Seq()
		return false, seq, seq, h.changed
	}
	return true, h.floor, h.head, h.changed
}

// waitHead blocks until the hub has ingested seq (the projector already has).
func (h *Hub) waitHead(ctx context.Context, seq uint64, draining <-chan struct{}) bool {
	for {
		_, _, head, changed := h.bounds()
		if head >= seq {
			return true
		}
		select {
		case <-changed:
		case <-time.After(time.Second):
			// Cursor was settled before the hub saw any batch: re-evaluate.
		case <-draining:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

func startCursor(r *http.Request, h *Hub) (uint64, error) {
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		return strconv.ParseUint(v, 10, 64)
	}
	if v := r.URL.Query().Get("after"); v != "" {
		return strconv.ParseUint(v, 10, 64)
	}
	// "Now" is what this node's database reflects, which may be slightly ahead of
	// what the hub has rendered. The loop waits for the hub to catch up.
	return h.proj.Seq(), nil
}
