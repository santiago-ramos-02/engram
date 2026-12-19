[← Back to README](../README.md)

# Vendor memory layer

A vendor layer is a read-only Engram server that publishes a curated set of memories to paying customers. Agents search it next to their own memories. They can read it but never change it, and no single customer can download the whole corpus.

Everything Engram already does, the local store and Engram Cloud team sync, stays exactly as it is. The vendor layer sits on top. A client without `layers.json` behaves byte-for-byte as before.

```mermaid
flowchart TD
  A[Agent] --> M[engram mcp]
  M --> L[Local store and Engram Cloud sync: read/write]
  M --> V[Vendor server: read only, per-customer token]
```

## For customers

### Connect

Create `layers.json` in the Engram data directory (`~/.engram/layers.json`, or under `ENGRAM_DATA_DIR` when set):

```json
{
  "vendor": {
    "url": "https://memories.example.com",
    "token_env": "ENGRAM_VENDOR_TOKEN",
    "timeout_ms": 3000
  }
}
```

Put the token you received in the environment variable that `token_env` names, then restart the agent. The token never goes in the file. `timeout_ms` is optional and defaults to 3000.

The `url` must use `https`, because every request carries your token and your search text. Plain `http` is accepted only for a server on your own machine (`localhost`, `127.0.0.0/8` or `::1`); any other `http` URL shows `vendor unavailable: vendor url must use https`. Engram never follows redirects from the vendor server: a redirect shows as `vendor unavailable: vendor server answered HTTP <status>`.

### What agents see

- `mem_search` queries your local store and the vendor server in parallel and merges both lists by reciprocal rank fusion. Ties go to your local memories, and `limit` applies after the merge.
- Vendor results carry `vendor:<id>` and `[vendor <revision>]` on their block. Your own results keep their usual format.
- The vendor server returns previews only, with the same `limit` as ordinary Engram search. `mem_get_observation` fetches the full text with `id: 1234, layer: "vendor"` or `id: "vendor:1234"`.
- `mem_context` never includes vendor memories.
- If the vendor server is slow, down or misconfigured, search still returns your memories, with a `vendor unavailable: <reason>` notice.

### Override or hide a vendor memory

Memories match across layers by `topic_key`.

- To override a vendor memory, save your own memory with the same `topic_key`. Search shows yours in its place with `shadows: vendor:1234 @ <revision>` underneath. If the vendor memory changes later, the result adds `stale override: vendor changed since <your updated_at>`.
- To hide one without replacing it, save a memory with its `topic_key` and type `vendor-suppression`.

Both are ordinary memories. Engram Cloud syncs them to your team like any other memory, and deleting them brings the vendor memory back.

Writes that name a vendor ID fail with `vendor memories are read-only; save a local memory with the same topic_key instead`.

### Limits

Each customer can fetch a limited number of distinct vendor memories per calendar month (UTC). Reading a memory you already fetched this month is always free. When the limit is reached, search shows `vendor unavailable: monthly memory limit reached` and your local memories keep working. The count resets on the first day of the next month.

## Running a vendor server

### Prepare the data

Keep the vendor corpus in its own data directory, separate from your working memories, so customer queries can only ever reach what you chose to publish:

```sh
export ENGRAM_DATA_DIR=/srv/engram-vendor/data
engram save "Retry policy for X" "..." --project vendor --type pattern
```

Give every memory a `topic_key` in `family/name` form, such as `pattern/retry-policy` (for example with `mem_save` from an agent pointed at this data directory) so customers can override it.

### Issue tokens

The tokens file holds one customer per line: the SHA-256 of the token in hex, the customer id (no spaces), and optionally a monthly fetch limit for that customer. Lines starting with `#` are comments, and a malformed line authorizes nobody.

```sh
TOKEN=$(openssl rand -hex 32)          # send this to the customer
printf %s "$TOKEN" | sha256sum         # put this hash in the tokens file
```

```text
# hash                                                            customer   options
3f2a...e91c                                                       acme
9b07...44d0                                                       globex     max_fetches=200
```

The server reads the file on every request: adding a line grants access and removing it revokes access immediately, without a restart. If the file cannot be read, every request fails with 503; access is never left open.

### Start the server

```sh
ENGRAM_DATA_DIR=/srv/engram-vendor/data \
engram serve --read-only \
  --tokens /srv/engram-vendor/tokens.txt \
  --revision 2026.12.3 \
  --usage /srv/engram-vendor/usage.json \
  --max-fetches 50 \
  --coverage-alert 30
```

| Flag | Meaning |
| --- | --- |
| `--read-only` | Serve only `GET /health`, `GET /layer/info`, `GET /search` and `GET /observations/{id}`. Any other method answers 403 `layer is read-only`; any other GET path answers 404. Cannot be combined with `--session-owned`. |
| `--tokens <file>` | Required. Customer tokens, described above. |
| `--revision <revision>` | Required. Returned by `/layer/info` and on every response as `X-Engram-Layer-Revision`. Restart with a new value whenever you publish changes. |
| `--usage <file>` | Required. Per-customer usage, outside the data directory. |
| `--max-fetches <n>` | Distinct memories a customer can fetch per UTC month, 1 or more. Default 50. A tokens-file `max_fetches=<n>` overrides it per customer (`0` blocks fetches). |
| `--coverage-alert <percent>` | Share of the corpus (1-100) one customer can fetch in a month before an alert. Default 30. |

`--tokens`, `--revision`, `--usage`, `--max-fetches` and `--coverage-alert` are rejected without `--read-only`.

The server refuses to start when the tokens file cannot be read, when `--usage` points inside the data directory, or when the usage file is corrupt. Engram listens on `127.0.0.1` only. Expose it through a reverse proxy that terminates TLS, and forward the `Authorization` header.

### How the corpus is protected

Retrieved text can always be copied. The protections make sure no single customer can collect all of it:

- **Search before fetch.** `/search` always returns previews (title, type, `topic_key`, a preview of up to 300 characters, ID and timestamps), whatever format the client asks for. Searches are not counted or capped, and `limit` works as in ordinary Engram search. Full text comes only from `/observations/{id}`, and only for IDs a search returned to that same customer. Any other ID answers exactly like a missing one, so IDs cannot be walked or probed.
- **Known limit: short memories.** A memory of 300 characters or less fits whole in its search preview, so customers can read it without a counted fetch. Keep memories you want metered longer than that.
- **Monthly fetch limit.** Past the limit, a fetch of a new memory answers 429 `monthly memory limit reached` with `X-Engram-Limit-Reset: <YYYY-MM-DD>`, the first day of next month in UTC.
- **Coverage alert.** When a customer's distinct fetches in a month pass the `--coverage-alert` share of all memories the server holds, the server writes one line to stderr, once per customer per month:

  ```json
  {"event":"coverage_alert","customer":"acme","fetched":31,"total":100,"month":"2026-12"}
  ```

### Logs and usage

For every `/search` and `/observations/{id}` request the server writes one JSON line to stderr with the time, the customer id and the IDs it returned. Query text is never logged or stored, because queries can contain the customer's code and data.

The usage file records, per customer, the IDs searches returned and the distinct memories fetched per month. It is rewritten atomically and survives restarts. Deleting a customer's entry resets their count and their searchable-ID history.
