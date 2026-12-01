# rpc-proxy

This tool implements `proxyd`, an RPC request router and proxy. It does the following things:

1. Whitelists RPC methods.
2. Routes RPC methods to groups of backend services.
3. Automatically retries failed backend requests.
4. Track backend consensus (`latest`, `safe`, `finalized` blocks), peer count and sync state.
5. Re-write requests and responses to enforce consensus.
6. Load balance requests across backend services.
7. Cache immutable responses from backends.
8. Provides metrics to measure request latency, error rates, and the like.


## Usage

Run `make proxyd` to build the binary. No additional dependencies are necessary.

To configure `proxyd` for use, you'll need to create a configuration file to define your proxy backends and routing rules.  Check out [example.config.toml](./example.config.toml) for how to do this alongside a full list of all options with commentary.

Once you have a config file, start the daemon via `proxyd <path-to-config>.toml`.


## WebSockets

WebSocket support is enabled with `ws_port`, `ws_backend_group`, and `ws_method_whitelist`. The whitelist controls which
methods are accepted on the WS endpoint. By default, accepted WS methods are proxied directly to the selected upstream
WS backend connection, which is the expected behavior for stateful methods such as `eth_subscribe`.

To enable a WS method to run through the intelligent filtering/load-balancing described below, also add it to
`rpc_method_mappings`. Mapped WS methods use backend-group forwarding, so they can receive transaction filtering, rate
limiting, retries, and consensus-aware routing. Transaction submission or validation methods that are whitelisted but
unmapped are rejected instead of being forwarded directly over WS.


## Consensus awareness

Starting on v4.0.0, `proxyd` is aware of the consensus state of its backends. This helps minimize chain reorgs experienced by clients.

To enable this behavior, you must set `consensus_aware` value to `true` in the backend group.

When consensus awareness is enabled, `proxyd` will poll the backends for their states and resolve a consensus group based on:
* the common ancestor `latest` block, i.e. if a backend is experiencing a fork, the fork won't be visible to the clients
* the lowest `safe` block
* the lowest `finalized` block
* peer count
* sync state

The backend group then acts as a round-robin load balancer distributing traffic equally across healthy backends in the consensus group, increasing the availability of the proxy.

A backend is considered healthy if it meets the following criteria:
* not banned
* avg 1-min moving window error rate ≤ configurable threshold
* avg 1-min moving window latency ≤ configurable threshold
* peer count ≥ configurable threshold
* `latest` block lag ≤ configurable threshold
* last state update ≤ configurable threshold
* not currently syncing

When a backend is experiencing inconsistent consensus, high error rates or high latency,
the backend will be banned for a configurable amount of time (default 5 minutes)
and won't receive any traffic during this period.


## Tag rewrite

When consensus awareness is enabled, `proxyd` will enforce the consensus state transparently for all the clients.

For example, if a client requests the `eth_getBlockByNumber` method with the `latest` tag,
`proxyd` will rewrite the request to use the resolved latest block from the consensus group
and forward it to the backend.

The following request methods are rewritten:
* `eth_getLogs`
* `eth_newFilter`
* `eth_getBalance`
* `eth_getCode`
* `eth_getTransactionCount`
* `eth_call`
* `eth_getStorageAt`
* `eth_getBlockTransactionCountByNumber`
* `eth_getUncleCountByBlockNumber`
* `eth_getBlockByNumber`
* `eth_getTransactionByBlockNumberAndIndex`
* `eth_getUncleByBlockNumberAndIndex`
* `debug_getRawReceipts`

And `eth_blockNumber` response is overridden with current block consensus.


## Cacheable methods

Cache use Redis and can be enabled for the following immutable methods:

* `eth_chainId`
* `net_version`
* `eth_getBlockTransactionCountByHash`
* `eth_getUncleCountByBlockHash`
* `eth_getBlockByHash`
* `eth_getTransactionByBlockHashAndIndex`
* `eth_getUncleByBlockHashAndIndex`
* `debug_getRawReceipts` (block hash only)

## Meta method `consensus_getReceipts`

To support backends with different specifications in the same backend group,
proxyd exposes a convenient method to fetch receipts abstracting away
what specific backend will serve the request.

Each backend specifies their preferred method to fetch receipts with `consensus_receipts_target` config,
which will be translated from `consensus_getReceipts`.

This method takes a `blockNumberOrHash` (i.e. `tag|qty|hash`)
and returns the receipts for all transactions in the block.

Request example
```json
{
  "jsonrpc":"2.0",
  "id": 1,
  "params": ["0xc6ef2fc5426d6ad6fd9e2a26abeab0aa2411b7ab17f30a99d3cb96aed1d1055b"]
}
```

It currently supports translation to the following targets:
* `debug_getRawReceipts(blockOrHash)` (default)
* `alchemy_getTransactionReceipts(blockOrHash)`
* `parity_getBlockReceipts(blockOrHash)`
* `eth_getBlockReceipts(blockOrHash)`

The selected target is returned in the response, in a wrapped result.

Response example
```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "result": {
    "method": "debug_getRawReceipts",
    "result": {
      // the actual raw result from backend
    }
  }
}
```

See [op-node receipt fetcher](https://github.com/ethereum-optimism/optimism/blob/186e46a47647a51a658e699e9ff047d39444c2de/op-node/sources/receipts.go#L186-L253).


## Transaction UX monitor (`tx_monitor`)

When `[tx_monitor]` is enabled, proxyd passively measures the latency from
when an `eth_sendRawTransaction` request is received until the transaction
becomes visible in a block (and, optionally, in a subblocks preconfirmation
stream). The clock starts at request ingress, so the measured latency
includes proxyd-internal handling and the forward round-trip, not just the
backend-ack-to-block window. Transactions rejected by validation or by the
backend node (e.g. nonce too low) are never enrolled and so never counted.
Results are reported as `proxyd_txmon_*` metrics. The monitor is purely
observational: observations are non-blocking and never affect request
handling, and its state is in-memory and shared-nothing across replicas —
each proxyd instance only tracks the transactions it forwarded itself.
Setting `subblocks_ws_url` additionally measures preconfirmation latency from
a sequencer's subblocks websocket stream.

## Traffic tap (`traffic_tap`)

The traffic tap exports records of what proxyd saw to an HTTP collector: the
JSON-RPC calls clients made and how they were answered, every HTTP exchange
with a backend, and changes to a consensus-aware group's view. It is off by
default; see `[traffic_tap]` in `example.config.toml` for every key and its
default.

**It never affects a request.** With the tap disabled, each hook is a nil
check. With it enabled, a hook builds a small struct that references data
proxyd already holds (the client's params, the bytes sent to and received from
a backend) and does one non-blocking send into a bounded queue. Everything
else — parsing, hashing, size caps, encoding, gzip and HTTP — happens on the
tap's own goroutine. When the queue is full (`queue_max_records` or
`queue_max_bytes`) the record is dropped and counted; a slow, failing or
unreachable collector only causes drops, never a slower or failed client
request or poller call. Panics on the tap goroutine are recovered and counted.

### Transport

Records are sent as `POST <sink_url>` with `Content-Type: application/x-ndjson`
(and `Content-Encoding: gzip` unless `gzip = false`), one JSON object per line,
in sequence order, with headers `X-Tap-Instance`, `X-Tap-Batch-First-Seq` and
`X-Tap-Batch-Last-Seq`. Only a 2xx answer counts as delivered. One batch is in
flight at a time; a failed batch is retried with backoff, then dropped and
reported. A retried batch may arrive twice: deduplicate by (`i`, `b`, `s`).
A batch is sent when it reaches `batch_max_records` or `batch_max_bytes`, or
`flush_interval` after its first record. On shutdown the tap sends what is
queued, then a `stop` record, within `shutdown_timeout`.

### Records

Every record starts with the same envelope:
`{"v":1,"k":"<kind>","i":"<instance>","b":<boot>,"s":<seq>,"t_ns":<created>}`.
`i` is `instance` (default: the hostname), `b` is the process start time and
`s` counts from 1 in each run. Times are Unix nanoseconds, durations are
nanoseconds.

Every sequence number is either delivered or reported in exactly one `gap`
record: the tap numbers records as it takes them off the queue, and numbers
records dropped on a full queue at the point it notices them, so gap ranges are
contiguous. A collector can therefore tell "no traffic" (heartbeats arrive)
from "data lost" (a gap says how much and when) from "proxyd gone" (neither).

- `start`: the first record of a run, with the proxyd version and the effective
  settings (no URL or secret).
  `{"k":"start",...,"version":"<proxyd version>","tap":{"request_methods":["*"],"client_attempts":false,"poller_attempts":true,"consensus":true,"params_mode":"full","result_mode":"identity",...}}`
- `heartbeat`: sent when nothing else was sent for `heartbeat_interval`.
- `stop`: the last record of a clean shutdown.
- `gap`: records that will never be delivered. Reasons are `queue_full`,
  `sink` (dropped after failed posts), `internal` (a record the tap failed to
  encode) and `shutdown` (still queued when `shutdown_timeout` ran out).
  `{"k":"gap",...,"dropped":412,"first_seq":316,"last_seq":727,"from_ns":...,"to_ns":...,"reasons":{"queue_full":412}}`
- `request`: one per JSON-RPC call from a client (one per element of a batch),
  for the methods in `request_methods`, over HTTP and over WebSocket for
  messages handled on the RPC path. `params` are as the client sent them,
  before block-tag rewriting. `served_by` is `<group>/<backend>`, `cache`, or
  `proxyd` when proxyd answered itself (a locally answered method, a rejection,
  a value from consensus state). Submission methods (`eth_sendRawTransaction`,
  `eth_sendRawTransactionConditional`, `eth_sendBundle`) carry `tx` with the
  transaction hash (`hashes` for a bundle; omitted when the payload does not
  decode) and whether it was `forwarded` or `rejected`, with the check that
  rejected it (`rate_limit`, `decode`, `chain_id`, `sender_rate_limit`,
  `interop`, `tx_middleware`, ...) and its error message.
  `{"k":"request",...,"recv_ns":...,"done_ns":...,"req_id":"3f2a...","transport":"http","auth":"client_a","batch":{"n":3,"idx":0},"method":"eth_getBlockByNumber","params":["latest",false],"served_by":"main/node1","result":{"$block":{"number":"0x101","hash":"0x..","parentHash":"0x..","timestamp":"0x.."}}}`
  `{"k":"request",...,"method":"eth_sendRawTransaction","params":["0x02f8..."],"served_by":"proxyd","error":{"code":-32017,"message":"sender is over rate limit"},"tx":{"hash":"0x..","outcome":"rejected","reject":"sender_rate_limit: sender is over rate limit"}}`
- `attempt`: one per HTTP exchange with a backend — each retry, failover hop
  and multicall leg (including legs that finish after the client was answered)
  when `client_attempts` is set, and each consensus-poller call when
  `poller_attempts` is set. `calls` lists the upstream batch as sent, after
  rewriting, paired with the response elements.
  `{"k":"attempt",...,"start_ns":...,"dur_ns":1834000,"backend":"node1","group":"main","source":"poller","req_id":"","http_status":200,"calls":[{"method":"eth_getBlockByNumber","params":["latest",false],"result":{"$block":{...}}}]}`
- `consensus`: a consensus-aware group's view whenever it changes: the numbers
  `latest`, `safe` and `finalized` are rewritten to, the latest hash when
  known, and the backends serving traffic. It is sampled at the end of every
  consensus cycle (with `consensus_ha`, that samples the shared state).
  `{"k":"consensus",...,"group":"main","latest":257,"safe":225,"finalized":193,"latest_hash":"0x..","healthy":["node1","node2"]}`

### Bodies

`params_mode` and `result_mode` choose how values are recorded:

- `full`: as is, if its encoding is at most `max_body_bytes`; larger values
  become `{"$sha256":"0x..","$bytes":<n>}`.
- `identity`: `null` stays `null`; an object with both `hash` and `number` (a
  block or header) becomes `{"$block":{"number","hash","parentHash","timestamp"}}`;
  anything else becomes `{"$sha256":"0x..","$bytes":<n>}`.
- `none`: omitted.

A JSON string, number, boolean or null of at most 256 bytes is kept as is in
every mode but `none`, and results of submission methods are always recorded in
full. Digests in `attempt` records are over the bytes as received from the
backend; digests in `request` records are over proxyd's encoding of the value,
which is what the client received.

### Not recorded

- Client IP addresses, `X-Forwarded-For`, user agents, origins or any other
  request header; API keys; the secret in an authenticated path (`auth` is its
  configured alias, or `""`); backend URLs or credentials; the sink URL.
- Requests rejected before their JSON-RPC calls are parsed (unauthorized,
  body too large, malformed or oversized batches, draining), `proxyd_healthz`,
  and WebSocket messages that are relayed to the backend's WebSocket
  (subscriptions and their notifications) or rejected before the RPC path.

Notes: a WebSocket connection has one `req_id` for all its messages; the
`tx_monitor`'s block polls go through a backend group and appear as `client`
attempts with an empty `req_id`.

The tap reports itself in `proxyd_tap_records_total{kind}`,
`proxyd_tap_records_dropped_total{reason}`, `proxyd_tap_batches_total{result}`,
`proxyd_tap_post_duration_seconds{result}`, `proxyd_tap_queue_records`,
`proxyd_tap_queue_bytes` and `proxyd_tap_panics_total`.

## Frontend rate limits

`[rate_limit]` configures the base request quota and per-method quotas. A call to
a method with an override counts only against that method's quota; every other
call counts against the base quota.
By default, both are keyed by client IP, using `X-Forwarded-For` (or
`ip_header_override`) with a fallback to the connection's remote IP.
When `xff_trusted_hops` is unset, proxyd takes the leftmost header entry, which
the client controls. Behind trusted proxies, set `xff_trusted_hops` to the
number of trailing entries they append; the client IP is then the entry just
left of them (`0` takes the rightmost entry), and a header with no more
entries than that falls back to the connection's remote IP. The same client IP
is logged as `remote_ip`. This holds only if every request reaches proxyd
through exactly that many appending proxies: a caller that can reach proxyd
directly (for example through its ClusterIP Service) chooses its own key. It
cannot be combined with `ip_header_override`.

Set `use_auth_alias = true` to key authenticated requests by their configured
`[authentication]` alias instead:

```toml
[authentication]
"$CLIENT_A_KEY" = "client_a"
"$CLIENT_B_KEY" = "client_b"

[rate_limit]
use_auth_alias = true
base_rate = 100
base_interval = "1s"
use_redis = false

[rate_limit.method_overrides.debug_traceTransaction]
limit = 5
interval = "1s"
```

Different aliases have independent quotas even when they share an IP. Requests
with the same alias share a quota across IPs and credentials, including mapped
WebSocket calls and individual calls within HTTP batches. Unauthenticated
requests keep their IP-based quotas, and existing exemptions still apply.
An override's `global = true` disables Origin/User-Agent exemptions for that
method; its quota still uses the selected IP or alias.

### Per-alias overrides

With `use_auth_alias = true`, `[rate_limit.alias_overrides.<alias>]` replaces the
global limits for a single alias. Each key must be an alias defined in
`[authentication]`, otherwise proxyd fails to start.

```toml
# Own base: replaces the global base and all global method overrides.
[rate_limit.alias_overrides.client_a]
base_rate = 1000
base_interval = "1s"

[rate_limit.alias_overrides.client_a.method_overrides.debug_traceTransaction]
limit = 50
interval = "1s"

# Method overrides only: keeps the global base and global method overrides while adding/replacing the following method-override.
[rate_limit.alias_overrides.client_b.method_overrides.eth_getLogs]
limit = 0 # blocks eth_getLogs for client_b
interval = "1s"

# Unlimited, except for the methods it overrides.
[rate_limit.alias_overrides.client_c]
infinite_rate_limit = true

[rate_limit.alias_overrides.client_c.method_overrides.debug_traceTransaction]
limit = 10
interval = "1s"
```

- An alias has its own base when it sets both `base_rate` and `base_interval`, or
  `infinite_rate_limit = true`. Its limits are then only its own base and its own
  method overrides. **Global method overrides no longer apply to it**, so repeat
  any you still want under the alias.
- Otherwise the alias keeps the global base and global method overrides, and its
  method overrides replace or add to them.
- A method override sets both `limit` and `interval`, or `infinite_rate_limit = true`
  to leave that method unlimited for the alias. `limit = 0` blocks the method.
- `base_rate` must be greater than 0, intervals must be at least `1s`,
  `infinite_rate_limit` cannot be combined with the rate or limit fields at the
  same level, and an override must set something.
- `use_redis`, exemptions, `global`, `ip_header_override` and `error_message` stay
  global settings. Unknown keys under an override are ignored.

With `use_redis = true`, quotas are shared across proxyd instances using the same
Redis and alias configuration. Alias buckets use `rate_limit:auth_alias:<scope>:<alias>:<window>`
keys, where the scope is `main` or the method name; IP buckets keep their existing
keys. Without Redis, or during fallback to memory, quotas are local to each instance.

Rate-limit rejections are attributed by alias in
`proxyd_rpc_errors_total{auth="client_a", backend_name="proxyd", error_code="-32016"}`.
Directly relayed WebSocket methods are outside frontend rate limiting; add a
method to `rpc_method_mappings` as well as the WS whitelist to apply these limits.

## Metrics

See `metrics.go` for a list of all available metrics.

The metrics port is configurable via the `metrics.port` and `metrics.host` keys in the config.

## Adding Backend SSL Certificates in Docker

The Docker image includes the default Alpine CA certificate bundle. To add custom certificates, bind mount PEM files directly into `/etc/ssl/certs/`.
