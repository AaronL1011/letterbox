package jobs_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/jobs"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

type Ping struct {
	Text string `json:"text"`
}

type Tick struct {
	N int `json:"n"`
}

// recorder collects runs of a job and lets a test wait for them.
type recorder[T any] struct {
	mu   sync.Mutex
	runs []jobs.Job[T]
	ch   chan jobs.Job[T]
}

func newRecorder[T any]() *recorder[T] { return &recorder[T]{ch: make(chan jobs.Job[T], 64)} }

func (r *recorder[T]) add(j jobs.Job[T]) {
	r.mu.Lock()
	r.runs = append(r.runs, j)
	r.mu.Unlock()
	r.ch <- j
}

func (r *recorder[T]) next(t *testing.T, within time.Duration) jobs.Job[T] {
	t.Helper()
	select {
	case j := <-r.ch:
		return j
	case <-time.After(within):
		t.Fatalf("no run within %s", within)
		return jobs.Job[T]{}
	}
}

func (r *recorder[T]) none(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case j := <-r.ch:
		t.Fatalf("unexpected run: %+v", j)
	case <-time.After(d):
	}
}

func module(fn func(k *kernel.Kernel)) kernel.Module {
	return kernel.ModuleFunc{ID: "probe", Fn: func(k *kernel.Kernel) error { fn(k); return nil }}
}

func TestAJobRunsOnceWithItsData(t *testing.T) {
	rec := newRecorder[Ping]()
	h := kerneltest.Start(t, module(func(k *kernel.Kernel) {
		jobs.Define(k.Jobs, "probe.ping.v1", func(_ context.Context, j jobs.Job[Ping]) error { rec.add(j); return nil })
	}))
	jid, err := h.K.Jobs.Enqueue(t.Context(), Ping{Text: "hi"}, jobs.Tenant("t1"))
	if err != nil {
		t.Fatal(err)
	}
	j := rec.next(t, 5*time.Second)
	if j.ID != jid || j.Data.Text != "hi" || j.Tenant != "t1" || j.Attempt != 1 || j.Name != "probe.ping.v1" {
		t.Fatalf("job = %+v (want id %s)", j, jid)
	}
	rec.none(t, 300*time.Millisecond)
}

func TestFailedJobsRetryThenDeadLetter(t *testing.T) {
	var mu sync.Mutex
	fails := map[string]int{"flaky": 1, "doomed": 99}
	rec := newRecorder[Ping]()
	h := kerneltest.Start(t, module(func(k *kernel.Kernel) {
		jobs.Define(k.Jobs, "probe.ping.v1", func(_ context.Context, j jobs.Job[Ping]) error {
			rec.add(j)
			mu.Lock()
			defer mu.Unlock()
			if j.Data.Text == "broken" {
				return jobs.Permanent(errors.New("bad input"))
			}
			if fails[j.Data.Text] > 0 {
				fails[j.Data.Text]--
				return errors.New("transient")
			}
			return nil
		}, jobs.Retries(2), jobs.Backoff(50*time.Millisecond))
	}))
	ctx := t.Context()
	for _, s := range []string{"flaky", "doomed", "broken"} {
		if _, err := h.K.Jobs.Enqueue(ctx, Ping{Text: s}); err != nil {
			t.Fatal(err)
		}
	}
	tries := map[string][]int{}
	for range 2 + 3 + 1 { // flaky: fail, ok; doomed: 1 + 2 retries; broken: once
		j := rec.next(t, 5*time.Second)
		tries[j.Data.Text] = append(tries[j.Data.Text], j.Attempt)
	}
	rec.none(t, 400*time.Millisecond)
	if len(tries["flaky"]) != 2 || len(tries["doomed"]) != 3 || len(tries["broken"]) != 1 || tries["doomed"][2] != 3 {
		t.Fatalf("attempts = %v", tries)
	}

	var dead []jobs.DeadJob
	for range 50 {
		dead, _ = h.K.Jobs.Dead(ctx, 10)
		if len(dead) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(dead) != 2 {
		t.Fatalf("dead letters = %+v", dead)
	}
	byText := map[string]jobs.DeadJob{}
	for _, d := range dead {
		byText[string(d.Data)] = d
	}
	doomed, broken := byText[`{"text":"doomed"}`], byText[`{"text":"broken"}`]
	if doomed.Attempts != 3 || doomed.Error != "transient" || broken.Attempts != 1 || broken.Error != "bad input" || doomed.Name != "probe.ping.v1" {
		t.Fatalf("dead letters = %+v", dead)
	}

	// A retried dead letter runs again (and here succeeds) and leaves the list.
	mu.Lock()
	fails["doomed"] = 0
	mu.Unlock()
	if err := h.K.Jobs.Retry(ctx, doomed.Seq); err != nil {
		t.Fatal(err)
	}
	if j := rec.next(t, 5*time.Second); j.Data.Text != "doomed" || j.ID != doomed.ID || j.Attempt != 1 {
		t.Fatalf("retried = %+v", j)
	}
	if dead, _ = h.K.Jobs.Dead(ctx, 10); len(dead) != 1 {
		t.Fatalf("dead letters after retry = %+v", dead)
	}
}

func TestDelayedJobsWaitAndCanBeCancelled(t *testing.T) {
	rec := newRecorder[Ping]()
	h := kerneltest.Start(t, module(func(k *kernel.Kernel) {
		jobs.Define(k.Jobs, "probe.ping.v1", func(_ context.Context, j jobs.Job[Ping]) error { rec.add(j); return nil })
	}))
	ctx := t.Context()
	start := time.Now()
	if _, err := h.K.Jobs.Enqueue(ctx, Ping{Text: "later"}, jobs.In(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.K.Jobs.Enqueue(ctx, Ping{Text: "never"}, jobs.In(2*time.Second), jobs.Key("reminder")); err != nil {
		t.Fatal(err)
	}
	// Enqueueing the same key again moves it rather than adding another.
	if _, err := h.K.Jobs.Enqueue(ctx, Ping{Text: "never"}, jobs.In(3*time.Second), jobs.Key("reminder")); err != nil {
		t.Fatal(err)
	}
	if err := h.K.Jobs.Cancel(ctx, Ping{}, "reminder"); err != nil {
		t.Fatal(err)
	}
	j := rec.next(t, 6*time.Second)
	if j.Data.Text != "later" || time.Since(start) < time.Second {
		t.Fatalf("ran %q after %s", j.Data.Text, time.Since(start))
	}
	rec.none(t, 2500*time.Millisecond)
}

func TestKeysDropRepeatedEnqueues(t *testing.T) {
	rec := newRecorder[Ping]()
	h := kerneltest.Start(t, module(func(k *kernel.Kernel) {
		jobs.Define(k.Jobs, "probe.ping.v1", func(_ context.Context, j jobs.Job[Ping]) error { rec.add(j); return nil })
	}))
	a, _ := h.K.Jobs.Enqueue(t.Context(), Ping{Text: "once"}, jobs.Key("k"))
	b, _ := h.K.Jobs.Enqueue(t.Context(), Ping{Text: "once"}, jobs.Key("k"))
	if a != b || a == id.Nil {
		t.Fatalf("ids %s, %s", a, b)
	}
	rec.next(t, 5*time.Second)
	rec.none(t, 500*time.Millisecond)
}

func TestSchedulesFireRepeatedly(t *testing.T) {
	declared := newRecorder[Tick]()
	dynamic := newRecorder[Ping]()
	dir := t.TempDir()
	mods := func(repeat bool) kernel.Module {
		return module(func(k *kernel.Kernel) {
			jobs.Define(k.Jobs, "probe.tick.v1", func(_ context.Context, j jobs.Job[Tick]) error { declared.add(j); return nil })
			jobs.Define(k.Jobs, "probe.ping.v1", func(_ context.Context, j jobs.Job[Ping]) error { dynamic.add(j); return nil })
			if repeat {
				jobs.Repeat(k.Jobs, "fast", jobs.Every(time.Second), Tick{N: 7})
			}
		})
	}
	h := kerneltest.StartIn(t, dir, mods(true))
	a, b := declared.next(t, 4*time.Second), declared.next(t, 4*time.Second)
	if a.ID == b.ID || a.Data.N != 7 {
		t.Fatalf("firings %+v, %+v", a, b)
	}

	ctx := t.Context()
	if err := h.K.Jobs.Schedule(ctx, "user:1", jobs.Every(time.Second), Ping{Text: "digest"}, jobs.Tenant("t1")); err != nil {
		t.Fatal(err)
	}
	if j := dynamic.next(t, 4*time.Second); j.Tenant != "t1" || j.Data.Text != "digest" {
		t.Fatalf("scheduled = %+v", j)
	}
	if err := h.K.Jobs.Unschedule(ctx, Ping{}, "user:1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	for len(dynamic.ch) > 0 {
		<-dynamic.ch // a firing already under way
	}
	dynamic.none(t, 1500*time.Millisecond)

	// A schedule no longer declared is gone after a restart.
	h.Stop(t)
	for len(declared.ch) > 0 {
		<-declared.ch
	}
	kerneltest.StartIn(t, dir, mods(false))
	time.Sleep(300 * time.Millisecond)
	for len(declared.ch) > 0 {
		<-declared.ch // one left over from before the restart
	}
	declared.none(t, 2*time.Second)
}

func TestCronSpecs(t *testing.T) {
	for in, want := range map[string]string{
		"0 9 * * 1-5": "0 0 9 * * 1-5",
		"@daily":      "@daily",
		"*/5 * * * *": "0 */5 * * * *",
	} {
		if got := jobs.Cron(in).String(); got != want {
			t.Errorf("Cron(%q) = %q, want %q", in, got, want)
		}
	}
	loc, _ := time.LoadLocation("Europe/Berlin")
	if got := jobs.Cron("0 9 * * *").In(loc).String(); got != "0 0 9 * * * (Europe/Berlin)" {
		t.Errorf("zone: %q", got)
	}
}

func TestNextFiring(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	at := time.Date(2026, 3, 6, 10, 30, 0, 0, time.UTC) // a Friday, 11:30 in Berlin
	for _, c := range []struct {
		spec jobs.Spec
		want time.Time
	}{
		{jobs.Cron("0 9 * * 1-5"), time.Date(2026, 3, 9, 9, 0, 0, 0, time.UTC)}, // Monday
		{jobs.Cron("0 12 * * *").In(berlin), time.Date(2026, 3, 6, 11, 0, 0, 0, time.UTC)},
		{jobs.Cron("@hourly"), time.Date(2026, 3, 6, 11, 0, 0, 0, time.UTC)},
		{jobs.Every(90 * time.Second), at.Add(90 * time.Second)},
	} {
		got, err := c.spec.Next(at)
		if err != nil || !got.Equal(c.want) {
			t.Errorf("%s: %v %v, want %v", c.spec, got, err, c.want)
		}
	}
	for _, bad := range []string{"* * *", "61 * * * *", "0 25 * * *", "@sometimes", "0 9 * * mon-funday"} {
		if jobs.Cron(bad).Valid() == nil {
			t.Errorf("%q is valid", bad)
		}
	}
}
