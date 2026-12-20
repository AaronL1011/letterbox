# 0028. Models are configuration

Accepted (M5)

## Context

Apps run local models, hosted ones and gateways, often several at once.

## Decision

`APP_LLM_*` endpoints with presets, several at once, connected in `kernel.New` and checked at boot. Another
API is one `connect.Register` call. No default hosted provider; dev gets a stand-in.

## Consequences

- Switching models is an environment change.
- A misconfiguration fails at boot with what to set.
