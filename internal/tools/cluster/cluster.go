// Package cluster runs several nodes of the app binary on this machine as one
// cluster, for `make cluster` and `make bench`: each node is a process with its
// own data directory and HTTP port, and their embedded NATS servers route to
// each other (APP_NATS_CLUSTER, APP_NATS_ROUTES). Proxy puts a small load
// balancer in front of them.
package cluster

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Options configure a cluster.
type Options struct {
	Bin       string    // the app binary
	Nodes     int       // how many (3 for R3 JetStream)
	Dir       string    // data root: each node gets Dir/node-N
	Host      string    // address nodes listen on (default 127.0.0.1)
	HTTPPort  int       // node 1's HTTP port; the others follow (default 8081)
	RoutePort int       // node 1's route port; the others follow (default 6251)
	PublicURL string    // every node's APP_PUBLIC_URL; "" = each node's own
	Env       []string  // more settings for every node (KEY=value), over the environment
	Log       io.Writer // node output, each line prefixed with its name; nil = none
}

// Node is one process.
type Node struct {
	Name string
	URL  string // its own HTTP origin
	Cmd  *exec.Cmd

	done chan struct{}
	err  error
}

// Cluster is the running nodes.
type Cluster struct {
	Nodes []*Node
}

// Start launches the nodes. They come up together (each waits for the others
// to elect JetStream leaders); use Ready to wait for them.
func Start(o Options) (*Cluster, error) {
	if o.Nodes < 1 {
		return nil, errors.New("cluster: at least one node")
	}
	host := o.Host
	if host == "" {
		host = "127.0.0.1"
	}
	httpPort, routePort := o.HTTPPort, o.RoutePort
	if httpPort == 0 {
		httpPort = 8081
	}
	if routePort == 0 {
		routePort = 6251
	}
	routes := make([]string, o.Nodes)
	for i := range routes {
		routes[i] = net.JoinHostPort(host, strconv.Itoa(routePort+i))
	}
	for i := range o.Nodes {
		for _, p := range []int{httpPort + i, routePort + i} {
			// A leftover node on one of these ports would answer for a new one.
			var lc net.ListenConfig
			ln, err := lc.Listen(context.Background(), "tcp", net.JoinHostPort(host, strconv.Itoa(p)))
			if err != nil {
				return nil, fmt.Errorf("cluster: port %d is taken (a node left running?): %w", p, err)
			}
			_ = ln.Close()
		}
	}
	secret := rand.Text()
	c := &Cluster{}
	for i := range o.Nodes {
		name := "node-" + strconv.Itoa(i+1)
		addr := net.JoinHostPort(host, strconv.Itoa(httpPort+i))
		n := &Node{Name: name, URL: "http://" + addr, done: make(chan struct{})}
		public := o.PublicURL
		if public == "" {
			public = n.URL
		}
		dir := filepath.Join(o.Dir, name)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			c.Stop(time.Second)
			return nil, err
		}
		env := append(os.Environ(), o.Env...)
		env = append(env,
			"APP_ADDR="+addr, "APP_PUBLIC_URL="+public, "APP_DATA_DIR="+dir, "APP_NODE="+name,
			"APP_NATS_CLUSTER="+routes[i], "APP_NATS_ROUTES="+strings.Join(routes, ","),
			"APP_NATS_CLUSTER_SECRET="+secret,
		)
		if o.Nodes == 1 {
			env = append(env, "APP_NATS_CLUSTER=", "APP_NATS_ROUTES=")
		}
		n.Cmd = exec.CommandContext(context.Background(), o.Bin) //nolint:gosec // our own binary, named by the caller; Stop ends it
		n.Cmd.Env = env
		if err := n.start(o.Log); err != nil {
			c.Stop(time.Second)
			return nil, fmt.Errorf("cluster: %s: %w", name, err)
		}
		c.Nodes = append(c.Nodes, n)
	}
	return c, nil
}

func (n *Node) start(log io.Writer) error {
	if log == nil {
		log = io.Discard
	}
	out, err := n.Cmd.StdoutPipe()
	if err != nil {
		return err
	}
	n.Cmd.Stderr = n.Cmd.Stdout
	if err := n.Cmd.Start(); err != nil {
		return err
	}
	var mu sync.Mutex
	go func() {
		s := bufio.NewScanner(out)
		s.Buffer(make([]byte, 64<<10), 1<<20)
		for s.Scan() {
			mu.Lock()
			_, _ = fmt.Fprintf(log, "%-7s| %s\n", n.Name, s.Text())
			mu.Unlock()
		}
		n.err = n.Cmd.Wait()
		close(n.done)
	}()
	return nil
}

// Ready waits until every node answers /readyz.
func (c *Cluster) Ready(ctx context.Context) error {
	for _, n := range c.Nodes {
		for !n.Up(ctx) {
			select {
			case <-n.done:
				return fmt.Errorf("cluster: %s exited: %w", n.Name, n.err)
			case <-ctx.Done():
				return fmt.Errorf("cluster: %s not ready: %w", n.Name, ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	return nil
}

var probe = &http.Client{Timeout: time.Second}

// Up reports whether the node is serving.
func (n *Node) Up(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.URL+"/readyz", nil)
	if err != nil {
		return false
	}
	resp, err := probe.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusNoContent
}

// Stop asks the node to shut down gracefully, and kills it after timeout.
func (n *Node) Stop(timeout time.Duration) {
	if n.Cmd.Process == nil {
		return
	}
	_ = n.Cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-n.done:
	case <-time.After(timeout):
		_ = n.Cmd.Process.Kill()
		<-n.done
	}
}

// Stop stops every node, together.
func (c *Cluster) Stop(timeout time.Duration) {
	var wg sync.WaitGroup
	for _, n := range c.Nodes {
		wg.Go(func() { n.Stop(timeout) })
	}
	wg.Wait()
}

// RSS is the node's resident memory in bytes (from ps).
func (n *Node) RSS() (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "rss=", "-p", strconv.Itoa(n.Cmd.Process.Pid)).Output() //nolint:gosec // a pid
	if err != nil {
		return 0, err
	}
	kb, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return kb << 10, err
}
