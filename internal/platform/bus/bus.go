// Package bus runs the messaging backbone. By default it's a NATS server with
// JetStream embedded in this process, reached over an in-memory connection with no TCP
// and no ports. The same code runs distributed in two ways: the embedded servers of
// several nodes form a cluster of their own (Options.Cluster: each node listens for
// routes and dials the others), or every node connects to an external NATS cluster
// (Options.URL).
//
// Either way JetStream replicates every stream, key-value bucket and object store
// across the cluster: Bus.JS sets the replica count on whatever a module creates,
// so module code doesn't change between one node and many.
package bus

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Options configures the bus.
type Options struct {
	URL      string // external NATS URL; empty = embedded
	StoreDir string // JetStream storage for the embedded server
	Name     string // server / client name (unique per node in a cluster)
	Log      *slog.Logger

	Cluster  Cluster // for the embedded server: join these peers
	Replicas int     // copies of each stream; 0 = 1, or 3 when URL's server is clustered
	// Wait bounds how long Start waits for a clustered JetStream to be ready (its
	// peers up, a leader elected). Default 60s.
	Wait time.Duration
}

// Cluster is how embedded servers find each other.
type Cluster struct {
	Name   string   // cluster name (default "app")
	Listen string   // host:port for routes; empty = not clustered
	Routes []string // every node's host:port, this one included or not
	Secret string   // shared secret routes authenticate with (recommended)
}

// Failover is how quickly a consumer notices that the server holding it is gone
// (a node down in a cluster) and moves: pulls expire after PullExpiry, and
// servers send heartbeats at PullHeartbeat, two missed ones being a loss. Pass
// both to Consume and Messages.
var (
	PullExpiry    = jetstream.PullExpiry(10 * time.Second)
	PullHeartbeat = jetstream.PullHeartbeat(time.Second)
)

// Bus is a connected NATS client plus, when embedded, the server it owns.
type Bus struct {
	Conn *nats.Conn
	// JS creates streams, buckets and stores with the cluster's replica count.
	JS jetstream.JetStream
	// Replicas is the replica count JS applies (1 on a single node).
	Replicas int

	server *server.Server
}

// Clustered reports whether other nodes share this bus.
func (b *Bus) Clustered() bool { return b.Replicas > 1 || b.server == nil }

// Start brings up the bus.
func Start(o Options) (*Bus, error) {
	b := &Bus{}
	connOpts := []nats.Option{nats.Name(o.Name), nats.MaxReconnects(-1)}

	addr := o.URL
	if addr == "" {
		opts := &server.Options{
			ServerName: o.Name,
			JetStream:  true,
			StoreDir:   o.StoreDir,
			DontListen: true, // clients are in-process only; routes, if clustered, listen
			NoSigs:     true, // the kernel owns signals
			NoLog:      o.Log == nil,
		}
		if err := o.Cluster.apply(opts); err != nil {
			return nil, err
		}
		if opts.Cluster.Port != 0 {
			// The server only starts routing once its client listener is up, so a
			// clustered one listens: on loopback, a random port, behind a random token.
			// This process still connects in-process.
			token := rand.Text()
			opts.DontListen, opts.Host, opts.Port, opts.Authorization = false, "127.0.0.1", server.RANDOM_PORT, token
			connOpts = append(connOpts, nats.Token(token))
		}
		srv, err := server.NewServer(opts)
		if err != nil {
			return nil, fmt.Errorf("bus: %w", err)
		}
		if o.Log != nil {
			srv.SetLoggerV2(&logger{o.Log.With("component", "nats")}, false, false, false)
		}
		srv.Start()
		if !srv.ReadyForConnections(10 * time.Second) {
			srv.Shutdown()
			return nil, errors.New("bus: embedded server not ready")
		}
		b.server = srv
		addr = srv.ClientURL()
		connOpts = append(connOpts, nats.InProcessServer(srv))
	}

	nc, err := nats.Connect(addr, connOpts...)
	if err != nil {
		b.shutdownServer()
		return nil, fmt.Errorf("bus: connect: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		b.shutdownServer()
		return nil, fmt.Errorf("bus: jetstream: %w", err)
	}
	b.Replicas = o.Replicas
	if b.Replicas == 0 {
		b.Replicas = 1
		if o.Cluster.Listen == "" && o.URL != "" && nc.ConnectedClusterName() != "" {
			b.Replicas = 3
		}
	}
	b.Conn, b.JS = nc, &replicated{JetStream: js, n: b.Replicas}
	if err := b.ready(o); err != nil {
		nc.Close()
		b.shutdownServer()
		return nil, err
	}
	return b, nil
}

func (c Cluster) apply(o *server.Options) error {
	if c.Listen == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("bus: cluster listen %q: %w", c.Listen, err)
	}
	o.Cluster.Name = c.Name
	if o.Cluster.Name == "" {
		o.Cluster.Name = "app"
	}
	o.Cluster.Host = host
	if o.Cluster.Port, err = strconv.Atoi(port); err != nil {
		return fmt.Errorf("bus: cluster listen %q: %w", c.Listen, err)
	}
	if c.Secret != "" {
		o.Cluster.Username, o.Cluster.Password = "route", c.Secret
	}
	for _, r := range c.Routes {
		u := &url.URL{Scheme: "nats", Host: r}
		if c.Secret != "" {
			u.User = url.UserPassword("route", c.Secret)
		}
		o.Routes = append(o.Routes, u) // a route to this node itself is noticed and dropped
	}
	return nil
}

// ready waits until JetStream answers and, clustered, has peers enough to place
// streams: nodes started together come up together.
func (b *Bus) ready(o Options) error {
	wait := o.Wait
	if wait == 0 {
		wait = time.Minute
	}
	deadline := time.Now().Add(wait)
	var last error
	for {
		last = b.check()
		if last == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("bus: JetStream not ready after %s (are %d nodes up?): %w", wait, b.Replicas, last)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (b *Bus) check() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := b.JS.AccountInfo(ctx); err != nil {
		return err
	}
	if b.server == nil || b.Replicas <= 1 {
		return nil
	}
	info, err := b.server.Jsz(nil)
	if err != nil {
		return err
	}
	if info.Meta == nil || info.Meta.Leader == "" {
		return errors.New("no JetStream leader yet")
	}
	peers := 1 // the leader
	for _, p := range info.Meta.Replicas {
		if !p.Offline {
			peers++
		}
	}
	if peers < b.Replicas {
		return fmt.Errorf("%d of %d peers", peers, b.Replicas)
	}
	return nil
}

const attemptTimeout = 2 * time.Second

// retry repeats a create or update while a clustered JetStream is settling (a
// leader changing, a peer catching up): it answers "unavailable", or not at all.
//
// Each attempt gets attemptTimeout: a request to a leader that has just changed
// can go unanswered, and is better repeated than waited out.
func retry[T any](ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		actx, cancel := context.WithTimeout(ctx, attemptTimeout)
		v, err := fn(actx)
		cancel()
		if err == nil || !transient(err) || time.Now().After(deadline) || ctx.Err() != nil {
			return v, err
		}
		select {
		case <-ctx.Done():
			return v, err
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func transient(err error) bool {
	var api *jetstream.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode {
		case 10005, 10008, 10009, 10023: // no peers, unavailable, not the leader, insufficient resources
			return true
		}
		return api.Code == 503
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout) || errors.Is(err, nats.ErrNoResponders) ||
		errors.Is(err, jetstream.ErrJetStreamNotEnabled)
}

// replicated sets the replica count on what it creates, unless the config says.
type replicated struct {
	jetstream.JetStream
	n int
}

func (r *replicated) CreateStream(ctx context.Context, c jetstream.StreamConfig) (jetstream.Stream, error) {
	c.Replicas = cmp.Or(c.Replicas, r.n)
	return retry(ctx, func(ctx context.Context) (jetstream.Stream, error) { return r.JetStream.CreateStream(ctx, c) })
}

func (r *replicated) UpdateStream(ctx context.Context, c jetstream.StreamConfig) (jetstream.Stream, error) {
	c.Replicas = cmp.Or(c.Replicas, r.n)
	return retry(ctx, func(ctx context.Context) (jetstream.Stream, error) { return r.JetStream.UpdateStream(ctx, c) })
}

func (r *replicated) CreateOrUpdateStream(ctx context.Context, c jetstream.StreamConfig) (jetstream.Stream, error) {
	c.Replicas = cmp.Or(c.Replicas, r.n)
	return retry(ctx, func(ctx context.Context) (jetstream.Stream, error) { return r.JetStream.CreateOrUpdateStream(ctx, c) })
}

// Consumers inherit the stream's replicas; creating one can still meet a
// settling cluster.

func (r *replicated) CreateConsumer(ctx context.Context, stream string, c jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	return retry(ctx, func(ctx context.Context) (jetstream.Consumer, error) {
		return r.JetStream.CreateConsumer(ctx, stream, c)
	})
}

func (r *replicated) UpdateConsumer(ctx context.Context, stream string, c jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	return retry(ctx, func(ctx context.Context) (jetstream.Consumer, error) {
		return r.JetStream.UpdateConsumer(ctx, stream, c)
	})
}

func (r *replicated) CreateOrUpdateConsumer(ctx context.Context, stream string, c jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	return retry(ctx, func(ctx context.Context) (jetstream.Consumer, error) {
		return r.JetStream.CreateOrUpdateConsumer(ctx, stream, c)
	})
}

func (r *replicated) CreateKeyValue(ctx context.Context, c jetstream.KeyValueConfig) (jetstream.KeyValue, error) {
	c.Replicas = cmp.Or(c.Replicas, r.n)
	return retry(ctx, func(ctx context.Context) (jetstream.KeyValue, error) { return r.JetStream.CreateKeyValue(ctx, c) })
}

func (r *replicated) UpdateKeyValue(ctx context.Context, c jetstream.KeyValueConfig) (jetstream.KeyValue, error) {
	c.Replicas = cmp.Or(c.Replicas, r.n)
	return retry(ctx, func(ctx context.Context) (jetstream.KeyValue, error) { return r.JetStream.UpdateKeyValue(ctx, c) })
}

func (r *replicated) CreateOrUpdateKeyValue(ctx context.Context, c jetstream.KeyValueConfig) (jetstream.KeyValue, error) {
	c.Replicas = cmp.Or(c.Replicas, r.n)
	return retry(ctx, func(ctx context.Context) (jetstream.KeyValue, error) {
		return r.JetStream.CreateOrUpdateKeyValue(ctx, c)
	})
}

func (r *replicated) CreateObjectStore(ctx context.Context, c jetstream.ObjectStoreConfig) (jetstream.ObjectStore, error) {
	c.Replicas = cmp.Or(c.Replicas, r.n)
	return retry(ctx, func(ctx context.Context) (jetstream.ObjectStore, error) { return r.JetStream.CreateObjectStore(ctx, c) })
}

func (r *replicated) UpdateObjectStore(ctx context.Context, c jetstream.ObjectStoreConfig) (jetstream.ObjectStore, error) {
	c.Replicas = cmp.Or(c.Replicas, r.n)
	return retry(ctx, func(ctx context.Context) (jetstream.ObjectStore, error) { return r.JetStream.UpdateObjectStore(ctx, c) })
}

func (r *replicated) CreateOrUpdateObjectStore(ctx context.Context, c jetstream.ObjectStoreConfig) (jetstream.ObjectStore, error) {
	c.Replicas = cmp.Or(c.Replicas, r.n)
	return retry(ctx, func(ctx context.Context) (jetstream.ObjectStore, error) {
		return r.JetStream.CreateOrUpdateObjectStore(ctx, c)
	})
}

// Embedded reports whether this process runs the NATS server.
func (b *Bus) Embedded() bool { return b.server != nil }

// Close drains the connection and stops an embedded server.
func (b *Bus) Close(ctx context.Context) error {
	var err error
	if b.Conn != nil {
		done := make(chan struct{})
		b.Conn.SetClosedHandler(func(*nats.Conn) { close(done) })
		if err = b.Conn.Drain(); err == nil {
			select {
			case <-done:
			case <-ctx.Done():
				b.Conn.Close()
			}
		}
	}
	b.shutdownServer()
	return err
}

func (b *Bus) shutdownServer() {
	if b.server != nil {
		b.server.Shutdown()
		b.server.WaitForShutdown()
	}
}

// logger adapts slog to the NATS server's logger interface.
type logger struct{ l *slog.Logger }

func (l *logger) Noticef(f string, v ...any) { l.l.Debug(fmt.Sprintf(f, v...)) }
func (l *logger) Warnf(f string, v ...any)   { l.log(slog.LevelWarn, fmt.Sprintf(f, v...)) }
func (l *logger) Fatalf(f string, v ...any)  { l.l.Error(fmt.Sprintf(f, v...)) }
func (l *logger) Errorf(f string, v ...any)  { l.log(slog.LevelError, fmt.Sprintf(f, v...)) }

// routine is what a cluster says while nodes come and go: not worth a warning.
var routine = []string{
	"Waiting for routing to be established", "has not established contact with a meta leader",
	"Metalayer blocking snapshot", "store is closed", "Error trying to connect to route",
}

func (l *logger) log(level slog.Level, msg string) {
	for _, r := range routine {
		if strings.Contains(msg, r) {
			level = slog.LevelDebug
			break
		}
	}
	l.l.Log(context.Background(), level, msg)
}
func (l *logger) Debugf(f string, v ...any) { l.l.Debug(fmt.Sprintf(f, v...)) }
func (l *logger) Tracef(f string, v ...any) {}
