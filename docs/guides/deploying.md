# Deploying

The app is one static binary with its assets, NATS and SQLite inside. A deployment is that binary, a data
directory and some environment variables.

## Build

```sh
make build                              # bin/app for this machine
GOOS=linux GOARCH=amd64 make build      # or any other target; no cgo, so it cross-compiles
```

`bin/app` serves HTTP on `APP_ADDR`. Put TLS in front of it (a load balancer, Caddy, nginx, a platform's
router) and set `APP_PUBLIC_URL` to the public `https://` origin: that turns on `__Host-` secure cookies and
HSTS, and it's the origin passkeys and emailed links use.

## One node

```sh
APP_ENV=prod \
APP_ADDR=:8080 \
APP_PUBLIC_URL=https://app.example.com \
APP_DATA_DIR=/var/lib/app \
APP_SMTP_URL=smtps://user:pass@smtp.example.com:465 APP_MAIL_FROM=noreply@example.com \
./app
```

- **`APP_DATA_DIR`** holds everything: `nats/` (the event log, KV buckets, the object store for uploads, the
  job queue) and `app.db` (the SQLite projections). Give it a persistent volume.
- **Health:** `GET /healthz` answers 204 while the process is up; `GET /readyz` answers 204 once the
  projections have caught up with the log, so route traffic on `/readyz`.
- **Shutdown:** on SIGTERM the app stops taking requests, ends streams (browsers reconnect elsewhere or
  later, losing nothing) and lets in-flight requests finish, for up to `APP_SHUTDOWN_TIMEOUT` (10 s).
- **Behind a proxy,** set `APP_CLIENT_IP_HEADER` (for example `X-Forwarded-For`) so rate limits see clients'
  addresses. Only set it behind a proxy you trust, since clients can send the header themselves.
- **Mail:** without `APP_SMTP_URL`, production logs mail instead of sending it.
- **Configuration** is checked at boot: a bad value stops the app with a message naming the variable.
  Everything is listed in `.env.example` and the README.

## Backups and rebuilds

Event-backed projections can be rebuilt from the event log (0001). **Letterbox mail is different**: `durable.db` holds mailbox settings, workflow intent, drafts and outbound operations. NATS carries invalidations, not a replayable mail history. Follow the [Letterbox backup and restore guide](../deployment.md#4-data-layout-deletion-semantics-and-backup--restore); never discard durable databases to rebuild the mail cache.

- **Back up `nats/`.** Stop the node (or snapshot the volume) and copy the directory. On a cluster, every
  stream is on three nodes, so losing one node loses nothing; back up one node's `nats/` for disasters.
- **Rebuild a node's projections** by deleting `app.db` and starting it: the projector replays the log. Do the
  same after changing a projection's logic, since read models only hold what their projections wrote. For
  one module, a migration whose first line is `-- rebuild` (emptying its tables) does it on every node at
  start. A module added to a running app catches up by itself (0039).
- **Durability:** JetStream acknowledges a write once it's in the operating system, and flushes to disk
  periodically (every two minutes by default). A crashed process loses nothing; a power loss or kernel crash
  of a lone node can lose the last writes. A cluster covers this by replication (a write is acknowledged once
  a majority has it). See the backlog for making a single node sync every write.

## A cluster

The same binary on three (or five) machines, each with its own data directory (0035):

```sh
APP_NATS_CLUSTER=10.0.0.1:6250                                 # this node's route address
APP_NATS_ROUTES=10.0.0.1:6250,10.0.0.2:6250,10.0.0.3:6250      # every node's, the same everywhere
APP_NATS_CLUSTER_SECRET=…                                      # the same on every node
APP_NODE=node-1                                                # a stable, unique name per node
```

- Open the route port between the nodes only; it's protected by the secret but shouldn't face the internet.
- Put any load balancer in front, without sticky sessions, health-checking `/readyz`.
- Each stream is kept on `APP_NATS_REPLICAS` nodes (default three). A cluster of three survives one node
  down; five survive two.
- A new cluster takes a few seconds to elect its leaders before nodes report ready.
- Rate limits, sessions and presence are shared through NATS. Reactors, jobs and routines run once per
  cluster.
- Roll out by restarting one node at a time, waiting for `/readyz` before the next.

`APP_NATS_URL=nats://…` makes the node a client of an external NATS cluster instead (JetStream enabled), for
when NATS is run separately.

## Telemetry

Set `OTEL_EXPORTER_OTLP_ENDPOINT` (and `OTEL_EXPORTER_OTLP_HEADERS` if your collector needs a key) to export
traces and metrics over OTLP/HTTP with JSON; `OTEL_SERVICE_NAME` names the service. Logs are JSON on stderr
in production, with `trace_id` and `span_id` on every line inside a request.
