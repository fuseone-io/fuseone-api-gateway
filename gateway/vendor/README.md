# Patched crates

Copies of published crates with fixes not yet released, wired in by
`[patch.crates-io]` in `../Cargo.toml`. Each copy is the crate as published on
crates.io plus the upstream commits listed here; nothing else is changed.

| Crate | Version | Upstream commits | Why |
|---|---|---|---|
| pingora-core | 0.9.1 | cloudflare/pingora 80b68c3, 56965c3 | pooled upstream connections were dropped by a race with the idle watcher ("failed to acquire reusable stream", cloudflare/pingora#998), so the gateway opened a new connection instead |
| pingora-pool | 0.9.1 | cloudflare/pingora 56965c3 | the same fix: `idle_poll` takes any guard |

Remove a copy, and its `[patch.crates-io]` line, once a pingora release
includes the commits.
