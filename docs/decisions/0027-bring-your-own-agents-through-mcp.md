# 0027. Bring-your-own agents through MCP

Accepted (M5)

## Context

People use their own agents (Claude, Cursor, SDKs) and want them to use the app.

## Decision

`/mcp` (Streamable HTTP, one JSON response per request, no session) serves the same tools with per-user
keys, hashed, read or read-write. `Confirm` calls become proposals in the key's thread.

## Consequences

- One tool surface for the built-in assistant and outside agents.
- Static keys, not OAuth, for now (backlog).
