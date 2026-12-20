# 0031. Telemetry exports OTLP/HTTP JSON with our own exporters

Accepted (M6)

## Context

The official OTLP exporters (gRPC and protobuf) cost about 11 MB of binary.

## Decision

Small in-house exporters speak OTLP/HTTP with JSON. Trace context travels in events (`Ev-Trace`) and job
headers, so one trace runs click → action → event → projection → SSE.

## Consequences

- `http/json` is the only accepted protocol.
- Hot-path spans are skipped unless tracing is on.
