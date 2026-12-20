// Package jobs runs background work, now, later or on a schedule, once per cluster,
// with retries and a dead-letter list. It's JetStream underneath: a work-queue
// stream shared by every node, whose own message schedules fire delayed and
// repeating jobs, so there's no leader election or polling.
//
// A job is a well-known, versioned struct, like an action:
//
//	type Reminder struct{ NoteID id.ID `json:"note_id"` }
//
//	jobs.Define(k.Jobs, "notes.remind.v1", func(ctx context.Context, j jobs.Job[Reminder]) error {
//	    _, err := k.Actions.Do(ctx, identity.SystemIn(j.Tenant), …) // keyed by j.ID, so a retry is harmless
//	    return err
//	})
//	k.Jobs.Enqueue(ctx, Reminder{NoteID: n}, jobs.In(24*time.Hour), jobs.Tenant(t))
//	jobs.Repeat(k.Jobs, "nightly", jobs.Cron("0 3 * * *"), Cleanup{}) // declared in code
//	k.Jobs.Schedule(ctx, "digest:"+user, jobs.Cron("0 9 * * 1-5").In(tz), Digest{User: user}) // at runtime
//
// Delivery is at least once: a job that fails (or whose node dies) runs again,
// after a backoff, up to its retries, then goes to the dead letters (Dead, Retry).
// Return Permanent(err) to skip the retries. Handlers must be idempotent: key
// external effects by Job.ID, which is stable across retries.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/aaronl1011/letterbox/internal/platform/bus"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/tracing"
	"github.com/aaronl1011/letterbox/internal/platform/worker"
)

// Stream names and subjects.
const (
	StreamName = "JOBS"      // pending work and schedules
	DeadStream = "JOBS_DEAD" // jobs that ran out of retries
	prefix     = "jobs"
	deadPrefix = "jobs_dead"
)

const (
	hdrID     = "Job-Id"
	hdrTenant = "Job-Tenant"
	hdrError  = "Job-Error"
	hdrTries  = "Job-Attempts"
	hdrLink   = "Job-Link" // a repeating schedule's creator, linked rather than parented
)

// Job is one run of a job: its payload plus where it came from.
type Job[T any] struct {
	ID      id.ID     // stable across retries (each firing of a schedule gets its own)
	Name    string    // the registered name
	Tenant  string    // the tenant it's for ("" = not tenant-scoped)
	Attempt int       // 1 on the first run
	Time    time.Time // when it was enqueued, or when its schedule fired
	Data    T
}

type def struct {
	name    string
	typ     reflect.Type
	fn      func(ctx context.Context, m meta, data []byte) error
	retries int
	timeout time.Duration
	workers int
	backoff []time.Duration
}

type meta struct {
	id      id.ID
	tenant  string
	attempt int
	time    time.Time
}

// Option tunes a job type.
type Option func(*def)

// Retries sets how many times a failed job is retried before it's a dead letter
// (default 5).
func Retries(n int) Option { return func(d *def) { d.retries = max(n, 0) } }

// Timeout bounds one run (default 5 minutes).
func Timeout(t time.Duration) Option { return func(d *def) { d.timeout = t } }

// Concurrency lets each node run up to n of these jobs at once (default 4).
func Concurrency(n int) Option { return func(d *def) { d.workers = max(n, 1) } }

// Backoff sets the waits between attempts (default worker.Backoff: 1s, 5s, 30s, 2m…).
func Backoff(ds ...time.Duration) Option { return func(d *def) { d.backoff = ds } }

// Queue holds the job types and runs them.
type Queue struct {
	log     *slog.Logger
	defs    map[string]*def
	byType  map[reflect.Type]*def
	repeats []repeat
	js      jetstream.JetStream

	// Ready runs before each job, so it reads current state. The kernel waits
	// for this node's projections to reach the event log's head.
	Ready func(context.Context) error

	runs     metric.Int64Counter
	duration metric.Float64Histogram
	mu       sync.Mutex
}

type repeat struct {
	key  string
	spec Spec
	v    any
}

// New creates an empty queue. It can't enqueue until Start.
func New(log *slog.Logger) *Queue {
	q := &Queue{log: log.With("component", "jobs"), defs: map[string]*def{}, byType: map[reflect.Type]*def{}}
	q.runs, _ = tracing.Meter().Int64Counter("app.job.runs", metric.WithDescription("Job runs by outcome"))
	q.duration, _ = tracing.Meter().Float64Histogram("app.job.duration", metric.WithUnit("s"), metric.WithDescription("Job run time"))
	return q
}

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+\.v[1-9][0-9]*$`)

// Define registers a job type: its payload type T, a versioned name
// (domain.verb.vN) and its handler. Each payload type backs one job.
func Define[T any](q *Queue, name string, fn func(ctx context.Context, j Job[T]) error, opts ...Option) {
	if !nameRe.MatchString(name) {
		panic(fmt.Sprintf("jobs: invalid name %q (want domain.verb.vN)", name))
	}
	t := reflect.TypeFor[T]()
	if _, dup := q.defs[name]; dup {
		panic(fmt.Sprintf("jobs: %q defined twice", name))
	}
	if other, dup := q.byType[t]; dup {
		panic(fmt.Sprintf("jobs: %s already backs %q", t, other.name))
	}
	d := &def{name: name, typ: t, retries: 5, timeout: 5 * time.Minute, workers: 4}
	d.fn = func(ctx context.Context, m meta, data []byte) error {
		var v T
		if err := json.Unmarshal(data, &v); err != nil {
			return Permanent(fmt.Errorf("decode %s: %w", name, err))
		}
		return fn(ctx, Job[T]{ID: m.id, Name: name, Tenant: m.tenant, Attempt: m.attempt, Time: m.time, Data: v})
	}
	for _, o := range opts {
		o(d)
	}
	q.defs[name] = d
	q.byType[t] = d
}

// Names lists the registered job types.
func (q *Queue) Names() []string {
	out := make([]string, 0, len(q.defs))
	for n := range q.defs {
		out = append(out, n)
	}
	return out
}

// ErrNotStarted is returned by enqueueing before the kernel has started.
var ErrNotStarted = errors.New("jobs: queue not started")

// EnqueueOption sets when and how a job runs.
type EnqueueOption func(*enqueue)

type enqueue struct {
	at     time.Time
	key    string
	tenant string
}

// In delays a job by d.
func In(d time.Duration) EnqueueOption { return func(e *enqueue) { e.at = time.Now().Add(d) } }

// At runs a job at t (or straight away if t is past).
func At(t time.Time) EnqueueOption { return func(e *enqueue) { e.at = t } }

// Tenant says which tenant a job is for (Job.Tenant).
func Tenant(t string) EnqueueOption { return func(e *enqueue) { e.tenant = t } }

// Key makes enqueueing idempotent: the same key gives the same job ID. A job
// enqueued now is dropped if one with its key was enqueued in the last two
// minutes (a retried reactor, say); a later one replaces the pending one with its
// key (so it can also be moved, or cancelled with Cancel).
func Key(k string) EnqueueOption { return func(e *enqueue) { e.key = k } }

// Enqueue adds a job. Its type picks the job (see Define).
func (q *Queue) Enqueue(ctx context.Context, v any, opts ...EnqueueOption) (id.ID, error) {
	d, err := q.lookup(v)
	if err != nil {
		return id.Nil, err
	}
	var e enqueue
	for _, o := range opts {
		o(&e)
	}
	jobID := id.New()
	if e.key != "" {
		jobID = id.Derive("job:"+d.name, e.key)
	}
	m, err := q.message(ctx, d, v, jobID, e.tenant)
	if err != nil {
		return id.Nil, err
	}
	if e.at.IsZero() || !e.at.After(time.Now()) {
		m.Subject = runSubject(d.name)
		if e.key != "" {
			m.Header.Set(jetstream.MsgIDHeader, jobID.String())
		}
	} else {
		m.Subject = atSubject(d.name, jobID)
		m.Header.Set("Nats-Schedule", "@at "+e.at.UTC().Format(time.RFC3339))
		m.Header.Set("Nats-Schedule-Target", runSubject(d.name))
	}
	return jobID, q.publish(ctx, m)
}

// Cancel drops a pending delayed job, given the key it was enqueued with.
func (q *Queue) Cancel(ctx context.Context, v any, key string) error {
	d, err := q.lookup(v)
	if err != nil {
		return err
	}
	return q.purge(ctx, atSubject(d.name, id.Derive("job:"+d.name, key)))
}

func (q *Queue) lookup(v any) (*def, error) {
	d, ok := q.byType[reflect.TypeOf(v)]
	if !ok {
		return nil, fmt.Errorf("jobs: %T is not a defined job", v)
	}
	return d, nil
}

func (q *Queue) message(ctx context.Context, d *def, v any, jobID id.ID, tenant string) (*nats.Msg, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("jobs: encode %s: %w", d.name, err)
	}
	m := &nats.Msg{Header: nats.Header{}, Data: data}
	m.Header.Set(hdrID, jobID.String())
	if tenant != "" {
		m.Header.Set(hdrTenant, tenant)
	}
	tracing.Inject(ctx, m.Header)
	return m, nil
}

func (q *Queue) publish(ctx context.Context, m *nats.Msg) error {
	q.mu.Lock()
	js := q.js
	q.mu.Unlock()
	if js == nil {
		return ErrNotStarted
	}
	_, err := js.PublishMsg(ctx, m)
	if err != nil {
		return fmt.Errorf("jobs: publish %s: %w", m.Subject, err)
	}
	return nil
}

func (q *Queue) purge(ctx context.Context, subject string) error {
	q.mu.Lock()
	js := q.js
	q.mu.Unlock()
	if js == nil {
		return ErrNotStarted
	}
	s, err := js.Stream(ctx, StreamName)
	if err != nil {
		return err
	}
	return s.Purge(ctx, jetstream.WithPurgeSubject(subject))
}

// Spec is when a repeating job fires.
type Spec struct {
	pattern string
	zone    *time.Location
}

// Cron fires on a five-field cron spec (minute hour day month weekday), in UTC
// unless In says otherwise. "@hourly", "@daily", "@weekly" and "@monthly" work too.
func Cron(spec string) Spec {
	if !strings.HasPrefix(spec, "@") && len(strings.Fields(spec)) == 5 {
		spec = "0 " + spec // NATS takes seconds first
	}
	return Spec{pattern: spec}
}

// Every fires at a fixed interval (at least a second), counted from when the
// schedule was set.
func Every(d time.Duration) Spec { return Spec{pattern: "@every " + d.String()} }

// In sets the time zone a cron spec is read in.
func (s Spec) In(loc *time.Location) Spec {
	if loc != time.UTC {
		s.zone = loc
	}
	return s
}

func (s Spec) String() string {
	if s.zone != nil {
		return s.pattern + " (" + s.zone.String() + ")"
	}
	return s.pattern
}

// Repeat declares a schedule in code. It's set when the app starts, and a
// schedule no longer declared is removed then. Each firing is a job of v's type
// with v as its payload. key names the schedule among others for the same job.
func Repeat(q *Queue, key string, spec Spec, v any) {
	if _, err := q.lookup(v); err != nil {
		panic(err)
	}
	q.repeats = append(q.repeats, repeat{key, spec, v})
}

// Schedule sets (or replaces) a schedule at runtime, such as one a person set
// up: each firing is a job of v's type, for the tenant in opts.
func (q *Queue) Schedule(ctx context.Context, key string, spec Spec, v any, opts ...EnqueueOption) error {
	d, err := q.lookup(v)
	if err != nil {
		return err
	}
	var e enqueue
	for _, o := range opts {
		o(&e)
	}
	m, err := q.scheduleMsg(ctx, d, schedSubject(d.name, key), spec, v, e.tenant)
	if err != nil {
		return err
	}
	return q.publish(ctx, m)
}

// Unschedule removes a schedule set with Schedule.
func (q *Queue) Unschedule(ctx context.Context, v any, key string) error {
	d, err := q.lookup(v)
	if err != nil {
		return err
	}
	return q.purge(ctx, schedSubject(d.name, key))
}

func (q *Queue) scheduleMsg(ctx context.Context, d *def, subject string, spec Spec, v any, tenant string) (*nats.Msg, error) {
	m, err := q.message(context.Background(), d, v, id.Derive("schedule", subject), tenant)
	if err != nil {
		return nil, err
	}
	// Firings shouldn't all belong to the trace that set the schedule: link it instead.
	if tp := tracing.Traceparent(ctx); tp != "" {
		m.Header.Set(hdrLink, tp)
	}
	m.Subject = subject
	m.Header.Set("Nats-Schedule", spec.pattern)
	m.Header.Set("Nats-Schedule-Target", runSubject(d.name))
	if spec.zone != nil {
		m.Header.Set("Nats-Schedule-Time-Zone", spec.zone.String())
	}
	return m, nil
}

func runSubject(name string) string { return prefix + ".run." + name }
func atSubject(name string, jobID id.ID) string {
	return prefix + ".at." + name + "." + jobID.String()
}
func schedSubject(name, key string) string {
	return prefix + ".sched." + name + "." + id.Derive("schedule:"+name, key).String()
}
func repeatSubject(name, key string) string {
	return prefix + ".repeat." + name + "." + id.Derive("repeat:"+name, key).String()
}

// Start creates the streams, sets declared schedules and starts working.
func (q *Queue) Start(ctx context.Context, js jetstream.JetStream) error {
	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:              StreamName,
		Description:       "Background jobs and their schedules",
		Subjects:          []string{prefix + ".>"},
		Storage:           jetstream.FileStorage,
		Retention:         jetstream.WorkQueuePolicy,
		Duplicates:        2 * time.Minute,
		AllowMsgSchedules: true,
		AllowRollup:       true,
	})
	if err != nil {
		return fmt.Errorf("jobs: stream: %w", err)
	}
	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:        DeadStream,
		Description: "Jobs that ran out of retries",
		Subjects:    []string{deadPrefix + ".>"},
		Storage:     jetstream.FileStorage,
		MaxAge:      30 * 24 * time.Hour,
		MaxMsgs:     100_000,
	})
	if err != nil {
		return fmt.Errorf("jobs: dead letters: %w", err)
	}
	q.mu.Lock()
	q.js = js
	q.mu.Unlock()
	if err := q.reconcile(ctx, js); err != nil {
		return err
	}
	for _, d := range q.defs {
		if err := q.consume(ctx, js, d); err != nil {
			return err
		}
	}
	return nil
}

// reconcile sets declared schedules (if changed) and removes undeclared ones.
func (q *Queue) reconcile(ctx context.Context, js jetstream.JetStream) error {
	s, err := js.Stream(ctx, StreamName)
	if err != nil {
		return err
	}
	want := map[string]*nats.Msg{}
	for _, r := range q.repeats {
		d, _ := q.lookup(r.v)
		subj := repeatSubject(d.name, r.key)
		m, err := q.scheduleMsg(context.Background(), d, subj, r.spec, r.v, "")
		if err != nil {
			return err
		}
		want[subj] = m
	}
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(prefix+".repeat.>"))
	if err != nil {
		return err
	}
	for subj := range info.State.Subjects {
		if _, ok := want[subj]; !ok {
			if err := s.Purge(ctx, jetstream.WithPurgeSubject(subj)); err != nil {
				return err
			}
		}
	}
	for subj, m := range want {
		if cur, err := s.GetLastMsgForSubject(ctx, subj); err == nil && same(cur, m) {
			continue // unchanged: keep its timing (an @every schedule restarts when set)
		}
		if _, err := js.PublishMsg(ctx, m); err != nil {
			return fmt.Errorf("jobs: schedule %s: %w", subj, err)
		}
	}
	return nil
}

func same(cur *jetstream.RawStreamMsg, m *nats.Msg) bool {
	if string(cur.Data) != string(m.Data) {
		return false
	}
	for _, h := range []string{"Nats-Schedule", "Nats-Schedule-Target", "Nats-Schedule-Time-Zone", hdrTenant} {
		if cur.Header.Get(h) != m.Header.Get(h) {
			return false
		}
	}
	return true
}

func (q *Queue) consume(ctx context.Context, js jetstream.JetStream, d *def) error {
	cons, err := js.CreateOrUpdateConsumer(ctx, StreamName, jetstream.ConsumerConfig{
		Durable:       "job_" + strings.ReplaceAll(d.name, ".", "_"),
		Description:   "job " + d.name,
		FilterSubject: runSubject(d.name),
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       worker.AckWait,
		MaxDeliver:    d.retries + 3, // handle buries the last failure; the spare covers a node dying mid-run
		MaxAckPending: max(64, 2*d.workers),
	})
	if err != nil {
		return fmt.Errorf("jobs %s: consumer: %w", d.name, err)
	}
	slots := make(chan struct{}, d.workers)
	cc, err := cons.Consume(func(m jetstream.Msg) {
		slots <- struct{}{}
		go func() {
			defer func() { <-slots }()
			q.handle(ctx, d, m)
		}()
	}, bus.PullExpiry, bus.PullHeartbeat)
	if err != nil {
		return fmt.Errorf("jobs %s: consume: %w", d.name, err)
	}
	go func() { <-ctx.Done(); cc.Stop() }()
	return nil
}

func (q *Queue) handle(ctx context.Context, d *def, m jetstream.Msg) {
	md, err := m.Metadata()
	if err != nil {
		_ = m.Term()
		return
	}
	h := m.Headers()
	mt := meta{tenant: h.Get(hdrTenant), attempt: int(md.NumDelivered), time: md.Timestamp}
	mt.id, _ = id.Parse(h.Get(hdrID))
	pctx, opts := ctx, []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindConsumer)}
	if sched := h.Get("Nats-Scheduler"); sched != "" && h.Get("Nats-Schedule-Next") != "purge" {
		// A repeating schedule's firing: its own ID, and its own trace.
		mt.id = id.Derive(sched, strconv.FormatUint(md.Sequence.Stream, 10))
		opts = append(opts, tracing.Link(h.Get(hdrLink)))
	} else {
		pctx = tracing.Extract(ctx, h)
	}
	opts = append(opts, trace.WithAttributes(tracing.String("job.name", d.name), tracing.String("job.id", mt.id.String()),
		tracing.Int("job.attempt", mt.attempt), tracing.String("tenant", mt.tenant)))
	sctx, span := tracing.Start(pctx, "job "+d.name, opts...)
	start := time.Now()
	err = worker.Run(sctx, m, d.timeout, func(ctx context.Context) error {
		if q.Ready != nil {
			if err := q.Ready(ctx); err != nil {
				return err
			}
		}
		return d.fn(ctx, mt, m.Data())
	})
	tracing.End(span, err)
	outcome := "ok"
	defer func() {
		attrs := metric.WithAttributes(tracing.String("job", d.name), tracing.String("outcome", outcome))
		q.runs.Add(ctx, 1, attrs)
		q.duration.Record(ctx, time.Since(start).Seconds(), attrs)
	}()
	if err == nil {
		_ = m.Ack()
		return
	}
	if ctx.Err() != nil {
		outcome = "interrupted"
		_ = m.Nak() // shutting down: another node (or our restart) takes it
		return
	}
	var perm *permanent
	if errors.As(err, &perm) || mt.attempt > d.retries {
		outcome = "dead"
		q.log.ErrorContext(sctx, "job failed for good", "job", d.name, "id", mt.id, "attempts", mt.attempt, "err", err)
		q.bury(ctx, d, m, mt, err)
		_ = m.Term()
		return
	}
	outcome = "retry"
	delay := worker.Delay(d.backoff, mt.attempt)
	q.log.WarnContext(sctx, "job failed, retrying", "job", d.name, "id", mt.id, "attempt", mt.attempt, "in", delay, "err", err)
	_ = m.NakWithDelay(delay)
}

// bury keeps a failed job in the dead letters, with why.
func (q *Queue) bury(ctx context.Context, d *def, m jetstream.Msg, mt meta, cause error) {
	dm := &nats.Msg{Subject: deadPrefix + "." + d.name, Header: nats.Header{}, Data: m.Data()}
	dm.Header.Set(hdrID, mt.id.String())
	if mt.tenant != "" {
		dm.Header.Set(hdrTenant, mt.tenant)
	}
	dm.Header.Set(hdrError, firstLine(cause.Error()))
	dm.Header.Set(hdrTries, strconv.Itoa(mt.attempt))
	if _, err := q.js.PublishMsg(context.WithoutCancel(ctx), dm); err != nil {
		q.log.Error("job dead letter lost", "job", d.name, "id", mt.id, "err", err)
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 1000 {
		s = s[:1000]
	}
	return s
}

// Permanent marks an error that retrying won't fix: the job goes straight to the
// dead letters.
func Permanent(err error) error { return &permanent{err} }

type permanent struct{ err error }

func (p *permanent) Error() string { return p.err.Error() }
func (p *permanent) Unwrap() error { return p.err }

// DeadJob is a job that ran out of retries.
type DeadJob struct {
	Seq      uint64 // its place in the dead letters (for Retry)
	Name     string
	ID       id.ID
	Tenant   string
	Error    string
	Attempts int
	Time     time.Time // when it was given up on
	Data     json.RawMessage
}

// Dead lists up to limit dead letters, newest first.
func (q *Queue) Dead(ctx context.Context, limit int) ([]DeadJob, error) {
	q.mu.Lock()
	js := q.js
	q.mu.Unlock()
	if js == nil {
		return nil, ErrNotStarted
	}
	s, err := js.Stream(ctx, DeadStream)
	if err != nil {
		return nil, err
	}
	info, err := s.Info(ctx)
	if err != nil {
		return nil, err
	}
	var out []DeadJob
	for seq := info.State.LastSeq; seq >= info.State.FirstSeq && seq > 0 && len(out) < limit; seq-- {
		m, err := s.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return out, err
		}
		dj := DeadJob{Seq: seq, Name: strings.TrimPrefix(m.Subject, deadPrefix+"."), Tenant: m.Header.Get(hdrTenant),
			Error: m.Header.Get(hdrError), Time: m.Time, Data: m.Data}
		dj.ID, _ = id.Parse(m.Header.Get(hdrID))
		dj.Attempts, _ = strconv.Atoi(m.Header.Get(hdrTries))
		out = append(out, dj)
	}
	return out, nil
}

// Retry runs a dead letter again, with fresh retries, and removes it from the list.
func (q *Queue) Retry(ctx context.Context, seq uint64) error {
	q.mu.Lock()
	js := q.js
	q.mu.Unlock()
	if js == nil {
		return ErrNotStarted
	}
	s, err := js.Stream(ctx, DeadStream)
	if err != nil {
		return err
	}
	m, err := s.GetMsg(ctx, seq)
	if err != nil {
		return err
	}
	name := strings.TrimPrefix(m.Subject, deadPrefix+".")
	if _, ok := q.defs[name]; !ok {
		return fmt.Errorf("jobs: %s is no longer defined", name)
	}
	rm := &nats.Msg{Subject: runSubject(name), Header: nats.Header{}, Data: m.Data}
	for _, h := range []string{hdrID, hdrTenant} {
		if v := m.Header.Get(h); v != "" {
			rm.Header.Set(h, v)
		}
	}
	if _, err := js.PublishMsg(ctx, rm); err != nil {
		return err
	}
	return s.DeleteMsg(ctx, seq)
}
