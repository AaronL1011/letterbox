# 0004. Provider-neutral models over raw HTTP

Superseded by 0028 (M0)

## Context

Model providers change faster than templates. SDKs are heavy and each speaks one API.

## Decision

A small `llm.Provider` interface with raw `net/http` adapters for OpenAI-compatible and Anthropic APIs,
configured endpoints, no default provider, and a `fake` for tests and development.

## Consequences

- Superseded in detail by 0028, which makes models pure configuration.
