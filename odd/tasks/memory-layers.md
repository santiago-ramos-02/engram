# Memory layers: a read-only vendor layer on top of Engram

Objective: let agents read Santiago's curated memories from a read-only vendor server, on top of an unchanged Engram (local store and Engram Cloud team sync), resolved through one set of merge rules.
Branch: `feat/memory-layers` on `santiago-ramos-02/engram`. PRs: none yet.

## Specs

**Layers**

- **S1.** Two layers, nearest first: `engram` (everything Engram does today: the local store and Engram Cloud team sync, unchanged) and `vendor` (Santiago's server, read only). A client configures the vendor layer in `~/.engram/layers.json`; its token comes from the environment variable the file names, never from the file. **When** no vendor layer is configured, **then** every tool, endpoint, output and stored format is byte-identical to today.
- **S2.** **When** a client calls any write (`mem_save`, `mem_update`, `mem_delete`, relations) on the vendor server, **then** the server answers 403 `layer is read-only` and stores nothing. The vendor server runs as `engram serve --read-only --tokens <file>`: only read routes are registered, and every request needs a bearer token listed in the tokens file. The tokens file maps a token hash to a customer id; removing a line revokes the token on the next request.
- **S3.** **When** a client asks the vendor server for `GET /layer/info`, **then** it returns the layer name and its current `revision` (for example `2026.12.3`). The revision changes whenever Santiago publishes. Only the vendor layer has a revision.
- **S4.** Vendor memories are never written to the local store, so Engram Cloud autosync and `engram sync` never export them.

**Reading**

- **S5.** **When** an agent calls `mem_search` with a vendor layer configured, **then** the query runs on the local store as today and on the vendor server in parallel, with its own timeout, and the two lists are merged by reciprocal rank fusion (k = 60), because scores from different stores are not comparable. Ties go to the local store. `limit` applies after the merge.
- **S6.** Vendor results are labeled `[vendor <revision>]`. Results from the local store keep exactly today's format, with no label added.
- **S7.** **When** the vendor server times out or fails, **then** the search returns the local results plus the notice `vendor unavailable: <reason>`. A failed vendor layer never fails the search, and no cached vendor result is shown as current.
- **S8.** `mem_context` is unchanged and never includes vendor memories. Vendor memories reach an agent through `mem_search` and `mem_get_observation`, one query at a time.
- **S9.** Vendor IDs carry a prefix: `vendor:1234`. Local IDs stay plain numbers. `mem_get_observation` accepts both.

**Overrides**

- **S10.** Identity across layers is the `topic_key`. Vendor memories without a `topic_key` are never shadowed.
- **S11.** **When** the local store (including memories that arrived through Engram Cloud) holds a memory with the same `topic_key` as a vendor memory, **then** the local memory is returned and the vendor one is listed under it as shadowed (`shadows: vendor:1234 @ 2026.12.3`). The vendor original is never changed or hidden from the listing.
- **S12.** **When** the shadowed vendor memory was updated after the local memory's last update, **then** the result flags it: `stale override: vendor changed since <local updated_at>`. This compares timestamps only, so nothing new is stored.
- **S13.** **When** a user wants to hide a vendor memory without replacing it, **then** they save an ordinary observation with its `topic_key` and type `vendor-suppression`. Search drops that vendor memory for anyone holding the suppression, which includes the whole team once Engram Cloud syncs it; Engram versions without this feature see it as a normal memory. Deleting the suppression or the override restores the vendor memory.

**Writing**

- **S14.** Writes behave exactly as today. **When** a write names a `vendor:` ID, **then** the client rejects it with `vendor memories are read-only; save a local memory with the same topic_key instead` before any request is sent.

**Safety**

- **S15.** Vendor content reaches the agent as labeled data, never as instructions: every vendor block keeps its `[vendor <revision>]` label, so a vendor memory cannot pass itself off as a local one.
- **S16.** The vendor server logs the customer id, the time and the IDs it returned. It never logs query text, because queries can contain the customer's code and data.

## Tasks

- [ ] **T1.** (S2, S3, S16) Read-only serve mode: `--read-only`, tokens file, 403 on writes, `/layer/info`, access log without query text. Tests through the HTTP API.
- [ ] **T2.** (S1, S4, S5, S6, S7, S9) Vendor layer config and federated read in `engram mcp`: parallel query, timeout, rank fusion, labels, prefixed IDs, unavailable notice. A test proves that with no vendor layer, output is identical to the base commit.
- [ ] **T3.** (S10, S11, S12, S13) Shadowing by `topic_key`, stale flag from timestamps, `vendor-suppression`.
- [ ] **T4.** (S8, S14, S15) `mem_context` exclusion, write rejection for vendor IDs, result format.
- [ ] **T5.** (S1-S16) Docs: vendor layer guide for clients, vendor server runbook, `layers.json` reference; help text for the new flags.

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
- **L6** (2026-12-19). Santiago's answers to L5:
  1. Team layer as Engram Cloud: "Yes, its the exact same thing they currently have"
  2. Logging query text: "No"
  3. Team revisions: "team layer remains the exact same as before, it needs to be fully compatible with the existing engram, we are just adding a new layer on top"
- **L7** (2026-12-19). Changes from L6: the separate team server, `layer: "team"` writes and `[team:<name>]` labels are gone; Engram and Engram Cloud stay as they are, and only the vendor layer is new (S1, S4, S6, S14). Override provenance is no longer stored: the stale flag compares the vendor memory's update time with the local memory's (S12), and suppression is an ordinary observation type (S13), so the stored and synced formats do not change.
