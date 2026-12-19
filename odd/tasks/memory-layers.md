# Memory layers: local, team and a read-only vendor layer

Objective: let agents read Santiago's curated memories from a read-only server, share team memories on a writable server, and keep their own local memories, resolved through one set of merge rules.
Branch: `feat/memory-layers` on `santiago-ramos-02/engram`. PRs: none yet.

## Specs

**Layers**

- **S1.** Three layers, nearest first: `local` (the user's own store, read and write), `team` (a shared server, read and write with a team token) and `vendor` (Santiago's server, read only). A client configures zero or more remote layers in `~/.engram/layers.json`; tokens come from the environment variable each layer names, never from the file. With no file, behavior is identical to today.
- **S2.** **When** a client calls any write (`mem_save`, `mem_update`, `mem_delete`, relations) on the vendor server, **then** the server answers 403 `layer is read-only` and stores nothing. The vendor server runs as `engram serve --read-only --tokens <file>`: only read routes are registered, and every request needs a bearer token listed in the tokens file. The tokens file maps a token hash to a customer id; removing a line revokes the token on the next request.
- **S3.** **When** a client asks the vendor server for `GET /layer/info`, **then** it returns the layer name and its current `revision` (for example `2026.12.3`). The revision changes whenever Santiago publishes.

**Reading**

- **S4.** **When** an agent calls `mem_search`, **then** the query goes to every configured layer in parallel, each with its own timeout, and the results are merged by reciprocal rank fusion (k = 60), because scores from different stores are not comparable. Ties go to the nearer layer. `limit` applies after the merge.
- **S5.** Every result is labeled with where it came from: `[local]`, `[team:<name>]` or `[vendor <revision>]`.
- **S6.** **When** a remote layer times out or fails, **then** the search returns the other layers' results plus a notice naming the missing layer (`vendor unavailable: timeout`). One failed layer never fails the search, and no cached result is shown as current.
- **S7.** `mem_context` includes `local` and `team` only. Vendor memories reach an agent through `mem_search` and `mem_get_observation`, one query at a time.
- **S8.** Remote observation IDs carry their layer: `team:56`, `vendor:1234`. Local IDs stay plain numbers, so existing calls keep working. `mem_get_observation` accepts all three forms.

**Overrides**

- **S9.** Identity across layers is the `topic_key`. Memories without a `topic_key` never shadow anything; they only add results.
- **S10.** **When** two layers hold a memory with the same `topic_key`, **then** the nearer layer's version is returned and the farther one is listed under it as shadowed (`shadows: vendor:1234 @ 2026.12.3`). The vendor original is never changed or hidden from the listing.
- **S11.** **When** a user overrides a vendor or team memory (saves a local memory with its `topic_key`), **then** the local memory records what it overrode: layer, ID and revision.
- **S12.** **When** the overridden memory changes after the override was made, **then** results flag the override as stale (`stale override: vendor changed since 2026.12.1`), so the user can see that an update may fix what they worked around.
- **S13.** **When** a user suppresses a remote memory (`mem_suppress` with its ID), **then** a local record with that `topic_key` and no content hides it from their results only. Deleting the suppression or the override restores the remote memory.

**Writing**

- **S14.** `mem_save` and `mem_update` write to `local` by default; `layer: "team"` writes to the team server. **When** a write names `layer: "vendor"` or a `vendor:` ID, **then** the client rejects it with `vendor memories are read-only; save a local override with the same topic_key instead` before any request is sent.

**Safety**

- **S15.** Vendor and team content reaches the agent as labeled data, never as instructions: the result format keeps the layer label on every line block so a remote memory cannot pass itself off as a local one.
- **S16.** The vendor server logs the customer id, the time and the IDs it returned. It does not log query text, because queries can contain the customer's code and data.

## Tasks

- [ ] **T1.** (S2, S3) Read-only serve mode: `--read-only`, tokens file, 403 on writes, `/layer/info`. Tests through the HTTP API.
- [ ] **T2.** (S1, S4, S5, S6, S8) Layer config and federated read in `engram mcp`: parallel fan-out, timeouts, rank fusion, labels, prefixed IDs, degraded notice.
- [ ] **T3.** (S9, S10, S11, S12, S13) Shadowing by `topic_key`, override provenance, stale flag, `mem_suppress`.
- [ ] **T4.** (S7, S14, S15, S16) Write routing and rejection, `mem_context` scope, result format, vendor access log.
- [ ] **T5.** (S1-S16) Docs: layers guide for clients, vendor server runbook, `layers.json` reference; help text for the new flags and tool.

## Log

- **L1** (2026-12-19). "How can i sell my memories? I think i can just make my forks have a read only version of the server. Where i can my memories server side and clients connect to it, they cannot override them, they can override their local instance, or maybe they can even have their server side memories, for sharing it between them, but mine can sit on a higher layer"
- **L2** (2026-12-19). Santiago approved writing the resolver's merge rules (precedence, conflict output, versioning) as a spec.
- **L3** (2026-12-19). Decisions in this draft, open to Santiago's change:
  - The resolver lives in the Go `engram mcp` server, not in gentle-engram, so customers on Claude Code, Codex or Cursor get it without Pi. Whether gentle-engram passes through `engram mcp` or the HTTP API still needs checking.
  - Nearer layer wins (local over team over vendor) with the shadowed version shown. Vendor-wins was rejected because the user knows their own project; silent local-wins was rejected because users would miss vendor fixes.
  - No offline cache of the vendor layer in v1; freshness is the product.
- **L4** (2026-12-19). Existing sharing in this repo (`docs/TEAM-USAGE.md`): Engram Cloud autosync pushes an enrolled project's observations to a cloud server, and `engram sync` exports chunks to `.engram/`. Both copy whole projects into other stores. The vendor layer must not work that way: a full copy hands over the product, and query-time reads are what make it sellable. The team layer could reuse Engram Cloud instead of a second server type; that is open below.
- **L5** (2026-12-19). Open questions for Santiago:
  - Is the team layer an Engram Cloud project (replicated, already built) or a remote layer queried live like the vendor layer (one mechanism for both)?
  - Should the vendor server log query text for product analytics, with customer consent, or never (S16 currently says never)?
  - Does a team layer get its own `revision` like the vendor layer, or only per-memory timestamps?
