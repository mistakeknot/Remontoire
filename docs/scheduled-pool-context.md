# Scheduled pool execution in a BB thread (retired)

Status: retired. This document described a design that ran the Codex backend
through `bb pool exec` inside a BB thread. Stock BB 0.52.0 removed that command,
so the design cannot work and was not replaced with a BB equivalent.

Remontoire no longer calls `bb`. Scheduled cycles need no BB thread context and
no pool input directory. The `codex` and `claude` backends run their CLIs
directly, and the `t3` backend dispatches a native T3 Code thread. See
[server operations](operations/linux-server.md#backends) for both and their limits.

Historical cycle receipts that record `pooled`, `pool-unconfirmed` or
`direct-fallback` transport remain valid.
