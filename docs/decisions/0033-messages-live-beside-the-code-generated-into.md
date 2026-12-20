# 0033. Messages live beside the code, generated into types

Accepted (M6)

## Context

Translations rot when keys are strings scattered from their use.

## Decision

`messages/<locale>.json` per package (`en` is the source), generated into typed Go methods and TS keys and
registered by the generated init. Stream partials render once per locale in use. Language names are a message,
not `x/text/language/display` (2.5 MB).

## Consequences

- Deleting a package deletes its messages.
- Battery pages are still English apart from the header (backlog).
