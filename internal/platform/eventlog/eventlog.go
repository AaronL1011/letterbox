// Package eventlog is the source of truth: an append-only JetStream stream of events.
//
// Subjects are evt.<tenant>.<aggregate>.<event-name>, for example
// evt.default.0190…c3.example.created.v1. A consumer can filter by tenant, by aggregate
// or by event type using ordinary subject wildcards.
//
// Every append is all-or-nothing and checks optimistic concurrency:
//   - One event is a plain publish.
//   - Several events are one atomic batch (NATS ≥ 2.12).
//   - Each aggregate's expected version is checked against the last sequence stored
//     on evt.<tenant>.<aggregate>.> (Nats-Expected-Last-Subject-Sequence[-Subject]).
//   - The first message carries Nats-Msg-Id = action ID, so a retried action is
//     rejected as a duplicate instead of being applied twice.
package eventlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/tracing"
)

// StreamName is the JetStream stream holding all events.
const StreamName = "EVENTS"

// Prefix is the subject root of all events.
const Prefix = "evt"

const (
	hdrEventID = "Ev-Id"
	hdrAction  = "Ev-Action"
	hdrActor   = "Ev-Actor"
	hdrClock   = "Ev-Clock"
	hdrAgent   = "Ev-Agent"
	hdrTrace   = "Ev-Trace" // a W3C traceparent
)

var (
	// ErrConflict means an aggregate moved past the expected version.
	ErrConflict = errors.New("eventlog: concurrent modification")
	// ErrDuplicate means this action ID was already committed.
	ErrDuplicate = errors.New("eventlog: duplicate action")
)

// Log appends to and reads from the event stream.
type Log struct {
	js jetstream.JetStream
	nc *nats.Conn
}

// Open ensures the stream exists with the expected configuration.
func Open(ctx context.Context, nc *nats.Conn, js jetstream.JetStream) (*Log, error) {
	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:               StreamName,
		Description:        "Application event log (source of truth)",
		Subjects:           []string{Prefix + ".>"},
		Storage:            jetstream.FileStorage,
		Retention:          jetstream.LimitsPolicy,
		Discard:            jetstream.DiscardNew,
		Duplicates:         10 * time.Minute,
		AllowAtomicPublish: true,
		DenyDelete:         true,
		DenyPurge:          true,
	})
	if err != nil {
		return nil, fmt.Errorf("eventlog: stream: %w", err)
	}
	return &Log{js: js, nc: nc}, nil
}

// JetStream exposes the underlying context (for consumers).
func (l *Log) JetStream() jetstream.JetStream { return l.js }

// LastSeq returns the stream's last sequence.
func (l *Log) LastSeq(ctx context.Context) (uint64, error) {
	s, err := l.js.Stream(ctx, StreamName)
	if err != nil {
		return 0, err
	}
	info, err := s.Info(ctx)
	if err != nil {
		return 0, err
	}
	return info.State.LastSeq, nil
}

// Subject returns the subject for an event.
func Subject(tenant string, agg id.ID, name string) string {
	return Prefix + "." + tenant + "." + agg.String() + "." + name
}

// AggregateFilter matches every event of one aggregate.
func AggregateFilter(tenant string, agg id.ID) string {
	return Prefix + "." + tenant + "." + agg.String() + ".>"
}

// EventFilter matches one event type in every tenant.
func EventFilter(name string) string { return Prefix + ".*.*." + name }

// TenantFilter matches every event of one tenant.
func TenantFilter(tenant string) string { return Prefix + "." + tenant + ".>" }

// Append commits the events a handler emitted. It returns the stored envelopes with
// their sequences.
func (l *Log) Append(ctx context.Context, c *catalog.Cmd) ([]catalog.Envelope, error) {
	pending := c.Events()
	if len(pending) == 0 {
		return nil, nil
	}
	expects := c.Expectations()
	checked := map[id.ID]bool{}
	trace := tracing.Traceparent(ctx)
	msgs := make([]*nats.Msg, len(pending))
	envs := make([]catalog.Envelope, len(pending))
	for i, p := range pending {
		data, err := json.Marshal(p.Data)
		if err != nil {
			return nil, fmt.Errorf("eventlog: marshal %s: %w", p.Name, err)
		}
		evID := id.New()
		m := nats.NewMsg(Subject(c.Tenant, p.Aggregate, p.Name))
		m.Data = data
		m.Header.Set(hdrEventID, evID.String())
		m.Header.Set(hdrAction, c.ActionID.String())
		if c.Actor != "" {
			m.Header.Set(hdrActor, c.Actor)
		}
		if c.Clock != "" {
			m.Header.Set(hdrClock, c.Clock)
		}
		if c.Agent != "" {
			m.Header.Set(hdrAgent, c.Agent)
		}
		if trace != "" {
			m.Header.Set(hdrTrace, trace)
		}
		if i == 0 {
			m.Header.Set(jetstream.MsgIDHeader, c.ActionID.String())
		}
		// The expectation must ride on the aggregate's first message in the batch:
		// the server refuses checks on subjects already staged in the same batch.
		if v, ok := expects[p.Aggregate]; ok && !checked[p.Aggregate] {
			checked[p.Aggregate] = true
			m.Header.Set(jetstream.ExpectedLastSubjSeqHeader, strconv.FormatUint(v, 10))
			m.Header.Set(jetstream.ExpectedLastSubjSeqSubjHeader, AggregateFilter(c.Tenant, p.Aggregate))
		}
		msgs[i] = m
		envs[i] = catalog.Envelope{
			Meta: catalog.Meta{ID: evID, Name: p.Name, Tenant: c.Tenant, Aggregate: p.Aggregate, Actor: c.Actor, Agent: c.Agent, Action: c.ActionID, Clock: c.Clock, Trace: trace},
			Data: data,
		}
	}

	var last uint64
	var err error
	if len(msgs) == 1 {
		last, err = l.publish(ctx, msgs[0])
	} else {
		last, err = l.batch(ctx, c.ActionID, msgs)
	}
	if err != nil {
		return nil, err
	}
	first := last - uint64(len(envs)) + 1 // atomic batches occupy contiguous sequences
	for i := range envs {
		envs[i].Seq = first + uint64(i)
		envs[i].Time = c.Now
	}
	return envs, nil
}

func (l *Log) publish(ctx context.Context, m *nats.Msg) (uint64, error) {
	ack, err := l.js.PublishMsg(ctx, m)
	if err != nil {
		return 0, classify(err)
	}
	if ack.Duplicate {
		return 0, ErrDuplicate
	}
	return ack.Sequence, nil
}

// batch publishes an atomic batch (ADR-50). Every message is a request, so a failure
// to stage is seen immediately. The server answers the commit message with a PubAck
// whose sequence is the batch's last.
func (l *Log) batch(ctx context.Context, batchID id.ID, msgs []*nats.Msg) (uint64, error) {
	bid := batchID.String()
	for i, m := range msgs {
		m.Header.Set("Nats-Batch-Id", bid)
		m.Header.Set("Nats-Batch-Sequence", strconv.Itoa(i+1))
		if i == len(msgs)-1 {
			m.Header.Set("Nats-Batch-Commit", "1")
		}
		resp, err := l.nc.RequestMsgWithContext(ctx, m)
		if err != nil {
			return 0, fmt.Errorf("eventlog: batch: %w", err)
		}
		if i < len(msgs)-1 && len(resp.Data) == 0 {
			continue // staged
		}
		var ack struct {
			Seq   uint64              `json:"seq"`
			Error *jetstream.APIError `json:"error,omitempty"`
		}
		if err := json.Unmarshal(resp.Data, &ack); err != nil {
			return 0, fmt.Errorf("eventlog: batch ack: %w", err)
		}
		if ack.Error != nil {
			return 0, classify(ack.Error)
		}
		if i == len(msgs)-1 {
			return ack.Seq, nil
		}
	}
	return 0, errors.New("eventlog: batch: no commit ack")
}

func classify(err error) error {
	var apiErr *jetstream.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode {
		case jetstream.JSErrCodeStreamWrongLastSequence, jetstream.JSErrCodeStreamWrongLastSequenceConstant:
			return fmt.Errorf("%w: %s", ErrConflict, apiErr.Description)
		case 10201, // JSAtomicPublishContainsDuplicateMessageErr
			10158: // JSStreamDuplicateMessageConflict: the same ID is in flight right now
			return ErrDuplicate
		}
	}
	return fmt.Errorf("eventlog: append: %w", err)
}

// Read returns the events matching filter with sequences in [from, to].
func (l *Log) Read(ctx context.Context, filter string, from, to uint64) ([]catalog.Envelope, error) {
	if from > to {
		return nil, nil
	}
	cons, err := l.js.OrderedConsumer(ctx, StreamName, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{filter},
		DeliverPolicy:  jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:    from,
	})
	if err != nil {
		return nil, err
	}
	var out []catalog.Envelope
	for {
		// No wait: everything up to `to` is already stored, and a waiting fetch
		// would idle out its timeout whenever fewer than 256 messages match.
		batch, err := cons.FetchNoWait(256)
		if err != nil {
			return nil, err
		}
		n := 0
		done := false
		for m := range batch.Messages() {
			n++
			env, err := FromMsg(m)
			if err != nil {
				continue
			}
			if env.Seq > to {
				done = true
				break
			}
			out = append(out, env)
			if md, _ := m.Metadata(); env.Seq == to || (md != nil && md.NumPending == 0) {
				done = true
			}
		}
		if err := batch.Error(); err != nil && !errors.Is(err, nats.ErrTimeout) {
			return out, err
		}
		if done || n == 0 {
			return out, nil
		}
	}
}

// FromMsg converts a stored JetStream message into an envelope.
func FromMsg(m jetstream.Msg) (catalog.Envelope, error) {
	md, err := m.Metadata()
	if err != nil {
		return catalog.Envelope{}, err
	}
	return parse(m.Subject(), m.Headers(), m.Data(), md.Sequence.Stream, md.Timestamp)
}

func parse(subject string, h nats.Header, data []byte, seq uint64, ts time.Time) (catalog.Envelope, error) {
	// evt.<tenant>.<aggregate>.<name…>
	parts := strings.SplitN(subject, ".", 4)
	if len(parts) != 4 || parts[0] != Prefix {
		return catalog.Envelope{}, fmt.Errorf("eventlog: unexpected subject %q", subject)
	}
	agg, err := id.Parse(parts[2])
	if err != nil {
		return catalog.Envelope{}, fmt.Errorf("eventlog: subject %q: %w", subject, err)
	}
	evID, _ := id.Parse(h.Get(hdrEventID))
	act, _ := id.Parse(h.Get(hdrAction))
	return catalog.Envelope{
		Meta: catalog.Meta{
			Seq: seq, ID: evID, Name: parts[3], Tenant: parts[1], Aggregate: agg,
			Actor: h.Get(hdrActor), Agent: h.Get(hdrAgent), Action: act, Time: ts.UTC(), Clock: h.Get(hdrClock),
			Trace: h.Get(hdrTrace),
		},
		Data: json.RawMessage(data),
	}, nil
}
