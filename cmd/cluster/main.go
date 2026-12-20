// Command cluster runs the app as a cluster on this machine: `make cluster`.
//
// It starts n nodes of bin/app (3 by default), each with its own SQLite and
// HTTP port, whose embedded NATS servers form one JetStream cluster (R3), and a
// load balancer in front at -addr that sends each request to the next node
// that's up. Stop a node (kill its pid) and the app carries on; Ctrl-C stops
// them all.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aaronl1011/letterbox/internal/tools/cluster"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "cluster:", err)
		os.Exit(1)
	}
}

func run() error {
	n := flag.Int("n", 3, "nodes")
	addr := flag.String("addr", "localhost:8080", "the load balancer's address")
	bin := flag.String("bin", "bin/app", "the app binary")
	dir := flag.String("dir", "data/cluster", "data root (a directory per node)")
	port := flag.Int("port", 8081, "node 1's HTTP port (the others follow)")
	flag.Parse()

	env := []string{}
	if os.Getenv("APP_ENV") == "" {
		env = append(env, "APP_ENV=dev") // dev mailbox, dev model, live reload
	}
	c, err := cluster.Start(cluster.Options{
		Bin: *bin, Nodes: *n, Dir: *dir, HTTPPort: *port,
		PublicURL: "http://" + *addr, Env: env, Log: os.Stdout,
	})
	if err != nil {
		return err
	}
	defer c.Stop(15 * time.Second)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := c.Ready(rctx); err != nil {
		return err
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", *addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: cluster.Proxy(ctx, c.Nodes), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	fmt.Printf("\n  %d nodes behind http://%s (each request to the next node that's up)\n", *n, *addr)
	for _, nd := range c.Nodes {
		fmt.Printf("    %-7s %s  pid %d\n", nd.Name, nd.URL, nd.Cmd.Process.Pid)
	}
	fmt.Printf("  Stop one (kill <pid>) and the app carries on. Ctrl-C stops them all.\n\n")
	<-ctx.Done()
	return srv.Close() // streams included; the nodes then drain theirs

}
