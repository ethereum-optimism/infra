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


## Multicall

With `routing_strategy = "multicall"`, a single `eth_sendRawTransaction` request is
sent to every backend in the group, and the first successful reply is returned.
Backends that are unhealthy (failing probe, error rate or average latency over the
configured thresholds) are skipped; if no backend is healthy, the transaction is
sent to all of them. A skipped backend is retried once its errors age out of the
5-minute error-rate window, as with fallback and consensus routing.

With `multicall_rpc_error_check = true`, a JSON-RPC error reply such as
`already known` or `nonce too low` does not end the request: proxyd keeps waiting
in case another backend accepts the transaction. `multicall_timeout` (off by
default) bounds that wait. When it elapses, proxyd returns an RPC error reply that
has already arrived; if none has, it returns the first one to arrive instead of
waiting for every backend. Transport errors alone never end the wait early, and
backend calls are never cancelled, so slow backends still receive the transaction.
Not every error is final (e.g. `transaction underpriced` from one node's price
floor), so with a timeout a client can get an error for a transaction that a
slower backend accepts.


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

### Timed HTTP caching

Opt read-only methods into response caching with a per-method TTL. Every request
parameter participates in the key (including call overrides and the full-transaction
flag); the JSON-RPC request ID does not. Keys use the original parameter JSON, so
formatting differences can produce separate entries.

```toml
[cache]
enabled = true

[cache.method_ttls]
eth_getBlockByNumber = "1s"
eth_getBalance = "1s"
eth_gasPrice = "1s"
```

All argument combinations for a configured method qualify, including numeric
blocks and `pending`. Each combination is cached separately. Configure only read-only methods;
transaction submissions, filter creation/polling, and subscriptions are rejected.
Other custom methods remain the operator's responsibility.

Existing `[cache]` configurations need no changes: `enabled`, `ttl` (default 1h),
and the built-in method list still apply. Built-in Redis keys remain compatible.
Legacy memory-only and memory-fallback caches retain their existing LRU behavior.
Redis writes and command metrics continue using `SETEX`.

Timed caching requires Redis and never falls back to memory. Without Redis configured,
timed methods bypass the cache; Redis read/write failures also fall through to backend
responses through the existing cache error handling. Existing Redis startup checks
still apply. This also applies when a timed method overrides a built-in cached method.

Rules replace the built-in policy for that method. Unlisted methods retain their
existing behavior. Only successful, non-null upstream results are stored. Results
answered locally from consensus state are not stored by timed rules. Both single
and batched HTTP requests use these rules; WebSocket forwarding does not.

Per-method TTLs must be positive whole seconds (e.g. `"1s"`, `"5s"`, `"1m"`)
and run from cache insertion, not block production. Fractional-second values are rejected.
Mutable results may lag by the TTL plus upstream latency/head lag; this is not
reorg-aware caching. Redis enforces expiry. Changing a method's TTL
uses separate Redis keys, so rolling deployments cannot reuse the old policy's entries.
Use a separate Redis namespace per chain/deployment. Existing cache metrics report
hits, misses, and errors by method. Concurrent misses are not coalesced.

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
