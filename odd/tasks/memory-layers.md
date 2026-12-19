# Memory layers: a read-only vendor layer on top of Engram

Objective: let agents read Santiago's curated memories from a read-only vendor server, on top of an unchanged Engram (local store and Engram Cloud team sync), resolved through one set of merge rules.
Branch: `feat/memory-layers` on `santiago-ramos-02/engram`. PRs: none yet.

## Specs

**Layers**

- **S1.** Two layers, nearest first: `engram` (everything Engram does today: the local store and Engram Cloud team sync, unchanged) and `vendor` (Santiago's server, read only). A client configures the vendor layer in `layers.json` in the Engram data directory (`~/.engram/layers.json` by default; `ENGRAM_DATA_DIR` moves it): `{"vendor": {"url": "https://memories.example.com", "token_env": "ENGRAM_VENDOR_TOKEN", "timeout_ms": 3000}}`. The token comes from the environment variable `token_env` names, never from the file; `timeout_ms` defaults to 3000. **When** no `layers.json` exists, **then** every tool, endpoint, output and stored format is byte-identical to today.
- **S2.** The vendor server runs as `engram serve --read-only --tokens <file> --revision <revision>` on a data directory that holds only vendor memories. It serves `GET /health`, `GET /layer/info`, `GET /search` and `GET /observations/{id}` and nothing else. **When** a client sends any other method to any path (a save, update, delete, relation or import), **then** the server answers 403 `layer is read-only` and stores nothing. **When** a client sends a GET to any other path (such as `/export` or `/context`), **then** the server answers 404, so the whole corpus can never be downloaded. Every request except `/health` needs `Authorization: Bearer <token>` with a token listed in the tokens file, else 401. The tokens file holds one `<sha256 hex of the token> <customer id>` per line, with `#` comments; it is read on every request, so removing a line revokes the token immediately. `--read-only` requires `--tokens` and `--revision`, those two are rejected without it, and `--read-only` cannot be combined with `--session-owned`.
- **S3.** **When** a client asks the vendor server for `GET /layer/info`, **then** it returns `{"name": "vendor", "revision": "<revision>"}`. Every response from a read-only server also carries the header `X-Engram-Layer-Revision: <revision>`. The revision changes whenever Santiago restarts the server with a new `--revision`. Only the vendor layer has a revision.
- **S4.** Vendor memories are never written to the local store, so Engram Cloud autosync and `engram sync` never export them.

**Reading**

- **S5.** **When** an agent calls `mem_search` with a vendor layer configured, **then** the query runs on the local store as today and on the vendor server in parallel, with its own timeout, and the two lists are merged by reciprocal rank fusion (k = 60), because scores from different stores are not comparable. Ties go to the local store. `limit` applies after the merge. The vendor query searches all of the vendor's projects; `type`, `match_mode` and `limit` apply to it, while the client's `project`, `scope` and `org` do not.
- **S6.** Vendor results are labeled `[vendor <revision>]`. Results from the local store keep exactly today's format, with no label added.
- **S7.** **When** the vendor server times out or fails, **then** the search returns the local results plus the notice `vendor unavailable: <reason>`. A failed vendor layer never fails the search, and no cached vendor result is shown as current.
- **S8.** `mem_context` is unchanged and never includes vendor memories. Vendor memories reach an agent through `mem_search` and `mem_get_observation`, one query at a time.
- **S9.** Vendor IDs are shown as `vendor:1234`. Local IDs stay plain numbers, and the existing numeric `id` argument keeps its schema. `mem_get_observation` fetches a vendor memory with `id: 1234, layer: "vendor"` or with `id: "vendor:1234"`.

**Overrides**

- **S10.** Identity across layers is the `topic_key`. Vendor memories without a `topic_key` are never shadowed.
- **S11.** **When** the local store (including memories that arrived through Engram Cloud) holds a memory with the same `topic_key` as a vendor memory, in the project the search resolved to (any project for `all_projects`), **then** the local memory is returned in the vendor memory's place and the vendor one is listed under it as shadowed (`shadows: vendor:1234 @ 2026.12.3`). The local memory appears even when it did not match the query itself, and only once. The vendor original is never changed or hidden from the listing.
- **S12.** **When** the shadowed vendor memory was updated after the local memory's last update, **then** the result flags it: `stale override: vendor changed since <local updated_at>`. This compares timestamps only, so nothing new is stored.
- **S13.** **When** a user wants to hide a vendor memory without replacing it, **then** they save an ordinary observation with its `topic_key` and type `vendor-suppression`. Search drops that vendor memory for anyone holding the suppression, which includes the whole team once Engram Cloud syncs it; Engram versions without this feature see it as a normal memory. Deleting the suppression or the override restores the vendor memory.

**Writing**

- **S14.** Writes behave exactly as today. **When** a write names a `vendor:` ID, **then** the client rejects it with `vendor memories are read-only; save a local memory with the same topic_key instead` before any request is sent.

**Safety**

- **S15.** Vendor content reaches the agent as labeled data, never as instructions: every vendor block keeps its `[vendor <revision>]` label, so a vendor memory cannot pass itself off as a local one.
- **S16.** For each `/search` and `/observations/{id}` request, the vendor server writes one JSON line to stderr with the time, the customer id and the IDs it returned. It never logs query text, because queries can contain the customer's code and data.

**Protection**

- **S17.** Search before fetch. On a read-only server, GET /search always answers in the compact format (title, type, topic_key, truncated preview) whatever response_format the client sends, and limit is capped at 10. Full content comes only from GET /observations/{id}. When a customer fetches an ID that no /search has ever returned to that same customer, then the server answers 404 "not found", exactly as for an ID that does not exist, so IDs cannot be walked or probed. Each compact entry also carries its `id`, `created_at` and `updated_at`, because the client shows the ID and S12 compares `updated_at`; none of them is content.
- **S18.** Coverage. The server records, per customer and calendar month (UTC), the distinct vendor memories that customer fetched with GET /observations/{id}, in a usage file given by --usage <file>, outside the vendor data directory so the Engram store format does not change. --read-only requires --usage. Re-reading a memory already fetched that month counts once. When a customer's distinct fetches that month pass --coverage-alert <percent> (default 30) of the memories the server holds, then the server writes one JSON line {"event":"coverage_alert","customer":"<id>","fetched":<n>,"total":<n>,"month":"<YYYY-MM>"} to stderr, once per customer per month. Like S16, it never records query text.
- **S19.** Monthly cap. --max-fetches <n> (default 50) limits the distinct memories a customer can fetch per calendar month. When a fetch would exceed it, then the server answers 429 "monthly memory limit reached" with header X-Engram-Limit-Reset: <first day of next month, UTC>, and the client shows "vendor unavailable: monthly memory limit reached" as in S7, local results unaffected. Re-reading a memory already fetched that month is always allowed. A tokens-file line may override the cap: <sha256> <customer id> max_fetches=<n>.

## Tasks

- [x] **T1.** (S2, S3, S16) Read-only serve mode: `--read-only`, tokens file, 403 on writes, `/layer/info`, access log without query text. Tests through the HTTP API. Evidence: `go test ./internal/server -run 'ReadOnlyLayer|WithoutReadOnlyLayer' -count=1` ok (20 tests); `go test ./cmd/engram -run 'ReadOnly|TestResolveServeOptions' -count=1` ok.
- [x] **T2.** (S1, S4, S5, S6, S7, S9) Vendor layer config and federated read in `engram mcp`: parallel query, timeout, rank fusion, labels, prefixed IDs, unavailable notice. A differential check against the base commit proves that with no vendor layer, output is identical. Evidence: `go test ./internal/layers -count=1` ok (15 tests); `go test ./internal/mcp -count=1` ok on the first pass (whole package); focused vendor run ok (70 tests) after the compact-envelope change.
- [x] **T3.** (S10, S11, S12, S13) Shadowing by `topic_key`, stale flag from timestamps, `vendor-suppression`. Evidence: shadowing, stale and suppression tests in `internal/mcp/vendor_layer_test.go` and `internal/layers/layers_test.go` pass.
- [x] **T4.** (S8, S14, S15) `mem_context` exclusion, write rejection for vendor IDs, result format. Evidence: `TestMemContextNeverIncludesVendor*`, the vendor write-rejection tests (fake vendor saw no request, local memory unchanged) and the S15 forged-content test pass.
- [x] **T5.** (S1-S19) Docs: vendor layer guide for clients, vendor server runbook, `layers.json` reference; help text for the new flags, including `--usage`, `--coverage-alert` and `--max-fetches`. Evidence: `docs/VENDOR-LAYER.md` (client guide and server runbook), DOCS.md CLI, `mem_search` and `mem_get_observation` entries and catalog rows; `printUsage` lists the serve flags (`TestServeReadOnlyHelpText`-style CLI test passes).
- [x] **T6.** (S17, S18, S19) Read-only protection: compact-only capped search, fetch only of IDs searched by the same customer, per-customer monthly usage file, coverage alert, monthly fetch cap with per-customer override; the client maps the 429 to the S7 notice. Tests through the HTTP API. Evidence: same runs; server-side RED was not observed (code written before tests), replaced by six deliberate breaks that each failed their test; client 429 tests pass.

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
- **L8** (2026-12-19). Santiago: "Go ahead and implement it all". Implementation decisions, recorded in the rewritten S1, S2, S3, S5, S9, S11 and S16:
  - The read-only server serves an allowlist of four routes instead of filtering the full router, and answers 404 for every other GET, because `/export` and `/context` would hand over the whole corpus.
  - The revision comes from `--revision` and travels on every response as `X-Engram-Layer-Revision`, so a client labels results without an extra request.
  - `mem_get_observation` keeps its numeric `id` schema and gains an optional `layer` argument; a string `vendor:1234` also works. Changing `id` to a string would break clients that validate the schema.
  - Engram's HTTP server binds 127.0.0.1 only; a public vendor server runs behind a TLS reverse proxy, which the runbook covers.
- **L9** (2026-12-19). Santiago added read-only protection (S17-S19, T6): "I understand that the value is on my memory, that is what im actually selling. I need to protect it." Retrieved text can still be copied; the goal is that no single customer can collect the whole corpus. S17 makes search compact-only because a plain GET /search returns full content today (internal/server/server.go, `handleSearch`; only `response_format=compact` returns previews), so without S17 the fetch cap would protect nothing.
- **L10** (2026-12-19). The existing compact projection (`store.CompactSearchProjection`) has no `created_at` or `updated_at`; S17's last sentence adds `id`, `created_at` and `updated_at` to the read-only compact entries so S12's stale flag keeps working. T6 is folded into T1 because T1 was not committed yet.
- **L11** (2026-12-19). Commits: f80ffa4 (T2-T4 client), 644d63e (T1 and T6 server, `engram mcp` loads `layers.json`), 4f15c2a (T5 docs), 57e1b1c (verifier fixes).
- **L12** (2026-12-19). Independent verification (risk item 2: tokens and read-only enforcement guard a sold corpus), with real binaries and scratch data dirs:
  - S1-S14 and S16-S19 pass. The S1 differential check compared `engram mcp` at ce33e97 and HEAD without `layers.json` on 12 calls (tools/list, mem_search variants, mem_get_observation, mem_context, mem_update): stdout identical except `serverInfo.version`, which differs only because the base was built outside git.
  - S15 was partial: vendor content in `mem_get_observation` printed at column 0, and vendor timestamps could carry line breaks. Fixed in 57e1b1c together with HEAD counting as a fetch, the case-sensitive Bearer scheme, and the client accepting plain http and following redirects.
  - Test runs: `go test ./internal/layers ./internal/server -count=1` ok; `go test ./internal/mcp -run 'Vendor|WithoutLayersFile|ContextNeverIncludesVendor|Search|GetObservation' -count=1` ok; `go test ./cmd/engram -run 'ReadOnly|TestResolveServeOptions' -count=1` ok.
  - Did not pass or did not run: the whole `go test ./cmd/engram` fails on this machine. Five cloud tests read the machine's real `ENGRAM_CLOUD_*` variables, and one of them hangs; with those unset, two hook tests failed in the full run and passed alone twice. None touches the vendor layer. Also not verified: a TLS reverse proxy in front of the server, a real month rollover (only an injected clock), and `engram sync`/cloud export of a client that used the vendor layer (checked through the store contents only).
  - T6 server-side RED was not observed because the code came before its tests; six deliberate breaks each failed their test instead.
- **L13** (2026-12-19). Open decision for Santiago: /search returns 300-character previews with no limit, so a vendor memory of 300 characters or less comes back whole without counting against the fetch cap, and repeated searches expose the first 300 characters of every memory. S17 allows this as written. Options: shorter previews that are always marked truncated, counting whole short previews as fetches, adding a monthly search cap, or recording it as a known limit. Known lesser limits: the usage file is rewritten under one mutex on every new searched or fetched ID, and searched IDs never expire; the overlay finds local overrides by exact `topic_key` only for keys in `family/name` form, and by full-text search otherwise.

