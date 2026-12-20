// Package config loads typed runtime configuration from the environment.
//
// Every setting is an explicit field with a default. There's no reflection and no
// config files: the environment is the interface (12-factor). `make dev` loads
// `.env` for convenience.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Env is the deployment environment.
type Env string

const (
	Dev  Env = "dev"
	Prod Env = "prod"
	Test Env = "test"
)

// Config is the complete runtime configuration.
type Config struct {
	Env             Env
	Addr            string        // listen address, e.g. ":8080"
	PublicURL       *url.URL      // externally visible origin, e.g. https://app.example.com
	DataDir         string        // directory for SQLite, JetStream and blobs
	NATSURL         string        // external NATS cluster; empty = embedded server
	Node            string        // this node's name (logs, NATS server and client name)
	Cluster         Cluster       // the embedded server's cluster, if it's in one
	WebDir          string        // dev only: serve assets from disk instead of the embedded FS
	LogLevel        slog.Level    // debug | info | warn | error
	ShutdownTimeout time.Duration // graceful-shutdown budget

	getenv func(string) string
}

// Get returns a raw setting by name, or def. Modules use it for their own settings
// (for example APP_SMTP_URL), so batteries own their configuration.
func (c Config) Get(key, def string) string {
	if c.getenv != nil {
		if v := strings.TrimSpace(c.getenv(key)); v != "" {
			return v
		}
	}
	return def
}

// Cluster is how embedded NATS servers on several nodes find each other: each
// listens for routes and dials the others, and JetStream replicates across them.
type Cluster struct {
	Listen   string   // APP_NATS_CLUSTER: host:port this node listens on for routes
	Routes   []string // APP_NATS_ROUTES: every node's route address (this one may be listed)
	Name     string   // APP_NATS_CLUSTER_NAME (default app)
	Secret   string   // APP_NATS_CLUSTER_SECRET: routes must present it
	Replicas int      // APP_NATS_REPLICAS: copies of each stream (default min(3, nodes))
}

// On reports whether the embedded server is clustered.
func (c Cluster) On() bool { return c.Listen != "" }

// Dev reports whether this is a development build/run.
func (c Config) Dev() bool { return c.Env == Dev }

// Secure reports whether the public origin is HTTPS (enables HSTS, secure cookies).
func (c Config) Secure() bool { return c.PublicURL.Scheme == "https" }

// Load reads configuration from the process environment.
func Load() (Config, error) { return LoadFrom(os.Getenv) }

// LoadFrom reads configuration using getenv, which makes it trivially testable.
func LoadFrom(getenv func(string) string) (Config, error) {
	get := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}

	var errs []error
	c := Config{
		Env:     Env(get("APP_ENV", string(Prod))),
		Addr:    get("APP_ADDR", ":8080"),
		DataDir: get("APP_DATA_DIR", "./data"),
		WebDir:  get("APP_WEB_DIR", "web/dist"),
		NATSURL: get("APP_NATS_URL", ""),
		Node:    get("APP_NODE", hostname()),
		getenv:  getenv,
	}

	switch c.Env {
	case Dev, Prod, Test:
	default:
		errs = append(errs, fmt.Errorf("APP_ENV: want dev|prod|test, got %q", c.Env))
	}

	if err := c.LogLevel.UnmarshalText([]byte(get("APP_LOG_LEVEL", "info"))); err != nil {
		errs = append(errs, fmt.Errorf("APP_LOG_LEVEL: %w", err))
	}

	d, err := time.ParseDuration(get("APP_SHUTDOWN_TIMEOUT", "10s"))
	if err != nil {
		errs = append(errs, fmt.Errorf("APP_SHUTDOWN_TIMEOUT: %w", err))
	}
	c.ShutdownTimeout = d

	if err := c.loadCluster(get); err != nil {
		errs = append(errs, err)
	}

	u, err := url.Parse(get("APP_PUBLIC_URL", "http://localhost:8080"))
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("APP_PUBLIC_URL: %w", err))
	case u.Scheme != "http" && u.Scheme != "https", u.Host == "":
		errs = append(errs, fmt.Errorf("APP_PUBLIC_URL: want an absolute http(s) origin, got %q", u))
	}
	c.PublicURL = u

	return c, errors.Join(errs...)
}

func (c *Config) loadCluster(get func(string, string) string) error {
	cl := Cluster{Listen: get("APP_NATS_CLUSTER", ""), Name: get("APP_NATS_CLUSTER_NAME", "app"), Secret: get("APP_NATS_CLUSTER_SECRET", "")}
	for r := range strings.SplitSeq(get("APP_NATS_ROUTES", ""), ",") {
		if r = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(r), "nats://")); r != "" {
			cl.Routes = append(cl.Routes, r)
		}
	}
	if raw := get("APP_NATS_REPLICAS", ""); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 5 {
			return fmt.Errorf("APP_NATS_REPLICAS: want 1–5, got %q", raw)
		}
		cl.Replicas = n
	}
	switch {
	case cl.Listen == "" && len(cl.Routes) > 0:
		return errors.New("APP_NATS_ROUTES needs APP_NATS_CLUSTER (the address this node listens on for routes)")
	case cl.Listen != "" && c.NATSURL != "":
		return errors.New("APP_NATS_CLUSTER is for the embedded server; with APP_NATS_URL, cluster that NATS instead")
	}
	for _, a := range append([]string{cl.Listen}, cl.Routes...) {
		if a == "" {
			continue
		}
		if _, port, err := net.SplitHostPort(a); err != nil || port == "" {
			return fmt.Errorf("APP_NATS_CLUSTER/APP_NATS_ROUTES: want host:port, got %q", a)
		}
	}
	if cl.Listen != "" && cl.Replicas == 0 {
		nodes := map[string]bool{cl.Listen: true}
		for _, r := range cl.Routes {
			nodes[r] = true
		}
		cl.Replicas = min(3, len(nodes))
	}
	c.Cluster = cl
	return nil
}

func hostname() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "node"
}
