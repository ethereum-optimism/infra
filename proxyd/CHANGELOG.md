# @eth-optimism/proxyd

## Unreleased

### Major Changes

- **Breaking:** `[backend] max_response_size_bytes` now defaults to 32 MiB instead of unlimited (`math.MaxInt64`). Backend responses larger than that are rejected. Operators who don't set this option and serve larger responses (e.g. large `debug_trace*` or `eth_getLogs` results) must set it explicitly; set it to a very large value to keep the previous behaviour.

### Minor Changes

- New `auth` label on `proxyd_rpc_calls_total`, `proxyd_http_request_by_method_duration_seconds`, `proxyd_http_response_codes_total`, `proxyd_cache_hits_total`, `proxyd_cache_misses_total`, `proxyd_cache_errors_total`, `proxyd_rpc_notifications_total`, `proxyd_tx_validation_results_total` and `proxyd_rpc_interop_validations_total`, so the outcome, latency and cache hits each API key gets can be seen per key. The value is the `[authentication]` alias of the caller's key, never the key itself, or `none` for requests without a key and for requests rejected with 401. Without `[authentication]` every series has `auth="none"`, so the number of series does not change. Queries that divide or join these metrics with others without aggregating (`sum by`) need `ignoring(auth)`.
- New optional `[rate_limit.redis]` table (`url`, `redis_cluster`, `fallback_to_memory`) puts the frontend rate-limit counters on their own Redis instead of `[redis]`, which they otherwise share with the response cache. A cache instance at `maxmemory` then no longer makes every request over the limit. Requires `use_redis = true`. Unset by default, unchanged behaviour.
- Multicall skips backends that are unhealthy (failing probe, error rate or average latency over the configured thresholds), and sends to all backends if none are healthy. New counter `proxyd_backend_group_multicall_skipped_total{backend_group, backend_name}`.
- New backend group option `multicall_timeout` (unset by default, unchanged behaviour). With `multicall_rpc_error_check`, once it elapses proxyd returns an RPC error reply that has already arrived (e.g. `already known`) instead of waiting for the slowest backend; if none has arrived, it returns the first one that does. Backend calls are not cancelled. New counter `proxyd_backend_group_multicall_timeouts_total{backend_group}`.
- New `[rate_limit]` option `xff_trusted_hops` (unset by default, unchanged behaviour). When set, the client IP used as the rate-limit key and logged as `remote_ip` is the `X-Forwarded-For` entry immediately left of that many proxy-appended entries, instead of the leftmost entry; `0` takes the rightmost entry. Behind a GCP Application Load Balancer, set it to `1`.
- New `[server]` option `request_log_sample_rate` (default `0`). Logs that fraction of HTTP requests at info as a one-line `served RPC request` summary, with `remote_ip`, method, HTTP status and duration. Unlike `enable_request_log`, it never logs request bodies. New counter `proxyd_client_ip_fallbacks_total{reason}` counts requests whose header was missing or too short, or whose selected entry was not an IP, so the peer address was used, and each fallback is logged at debug. WebSocket connection logs now include `remote_ip`.
- Added passive tx-UX monitor (`[tx_monitor]`): inclusion-latency histograms measured from `eth_sendRawTransaction` request receipt (covering proxyd-internal handling and the forward round-trip) to block/subblock visibility.
- Consensus HA: new backend group option `consensus_ha_serve_local_when_stale` (default `false`). When enabled, an instance whose copy of the shared consensus state has not been refreshed for longer than the lock period (e.g. it cannot reach Redis) serves its locally polled consensus state instead of the frozen shared state. Instances may briefly disagree on the head while this happens. New gauge `proxyd_group_consensus_ha_serving_local` is 1 while an instance does this.
- `[tx_validation_middleware]`: a request is now rejected when the validation response has no verdict for one of its transactions. Before, such a transaction passed. This does not depend on `fail_open`, which still only decides what happens when the validation service fails. A rejection of another transaction in the same request takes precedence. The new `tx_validation_results_total` results `missing_verdict_rejected` and `missing_verdict_allowed` count these requests, and a rejection logs a warning listing the hashes without a verdict. Verdict hashes are now matched case-insensitively.
  - **Operators running their own validation middleware:** it must now return a verdict (`true` or `false`) for every transaction in the request. If it only returns the unauthorized hashes, every request is rejected. Set the new option `allow_missing_verdicts = true` (default `false`) to let transactions without a verdict pass as before.
- The consensus poller's requests no longer count against `max_concurrent_rpcs`. They have their own per-backend limit, set by the new `[backend]` option `poller_concurrency_limit` (default `10`), so client traffic that fills `max_concurrent_rpcs` no longer delays health checks or gets healthy backends banned.

### Patch Changes

- The in-memory response cache (used when caching is enabled without Redis, or with `redis.fallback_to_memory`) is now bounded by size instead of a 4096-entry count, so large responses such as full-transaction `eth_getBlockByHash` can no longer exhaust the heap. New `[cache]` options `memory_max_bytes` (default 64 MiB, total budget) and `memory_max_entry_bytes` (default 2 MiB, compressed responses above it are not cached). Entries now expire after `cache.ttl` (default 1h), as Redis entries do. New counter `proxyd_memory_cache_oversized_total`. The Redis cache is unchanged.
- Consensus mode answers out-of-range `eth_getBalance`, `eth_getTransactionCount`, `eth_getCode`, `eth_getStorageAt`, `eth_getProof` and `eth_call` with a `-32001 block not found` error instead of a zero value, and an `eth_getLogs` or `eth_newFilter` range past the consensus head with `-32602 block range extends beyond current head block` instead of `[]` (`null` for `eth_newFilter`).
- Treat a `null` element in a backend's batch response as a bad response instead of panicking with a nil pointer dereference, which crashed the whole process.
- Consensus HA: a leader that fails to read or extend its Redis lock now steps down even when releasing the lock also fails (e.g. another node already took it). Previously it kept believing it was leader, stopped following the shared state, and served a frozen block head indefinitely.
- Return an invalid params error for `eth_getLogs` and `eth_newFilter` requests that omit the filter object, and recover from panics while processing WebSocket requests.
- Backend latency is now measured from when a request gets a `max_concurrent_rpcs` slot instead of from before it waits for one. Time queued for a slot under load was counted as backend latency, so healthy backends could cross `max_latency_threshold` and be marked unhealthy and banned from consensus. `proxyd_backend_avg_latency` therefore no longer rises when the limiter saturates; `proxyd_rpc_backend_request_duration_seconds` still includes the wait.

## 3.14.1

### Patch Changes

- 5602deec7: chore(deps): bump github.com/prometheus/client_golang from 1.11.0 to 1.11.1 in /proxyd
- 6b3cf2070: Remove useless logging

## 3.14.0

### Minor Changes

- 9cc39bcfa: Add support for global method override rate limit
- 30db32862: Include nonce in sender rate limit

### Patch Changes

- b9bb1a98a: proxyd: Add req_id to log

## 3.13.0

### Minor Changes

- 6de891d3b: Add sender-based rate limiter

## 3.12.0

### Minor Changes

- e9f2c701: Allow disabling backend rate limiter
- ca45a85e: Support pattern matching in exempt origins/user agents
- f4faa44c: adds server.log_level config

## 3.11.0

### Minor Changes

- b3c5eeec: Fixed JSON-RPC 2.0 specification compliance by adding the optional data field on an RPCError
- 01ae6625: Adds new Redis rate limiter

## 3.10.2

### Patch Changes

- 6bb35fd8: Add customizable whitelist error
- 7121648c: Batch metrics and max batch size

## 3.10.1

### Patch Changes

- b82a8f48: Add logging for origin and remote IP'
- 1bf9559c: Carry over custom limit message in batches

## 3.10.0

### Minor Changes

- 157ccc84: Support per-method rate limiting

## 3.9.1

### Patch Changes

- dc4f6a06: Add logging/metrics

## 3.9.0

### Minor Changes

- b6f4bfcf: Add frontend rate limiting

### Patch Changes

- 406a4fce: Unwrap single RPC batches
- 915f3b28: Parameterize full RPC request logging

## 3.8.9

### Patch Changes

- 063c55cf: Use canned response for eth_accounts

## 3.8.8

### Patch Changes

- 58dc7adc: Improve robustness against unexpected JSON-RPC from upstream
- 552cd641: Fix concurrent write panic in WS

## 3.8.7

### Patch Changes

- 6f458607: Bump go-ethereum to 1.10.17

## 3.8.6

### Patch Changes

- d79d40c4: proxyd: Proxy requests using batch JSON-RPC

## 3.8.5

### Patch Changes

- 2a062b11: proxyd: Log ssanitized RPC requests
- d9f058ce: proxyd: Reduced RPC request logging
- a4bfd9e7: proxyd: Limit the number of concurrent RPCs to backends

## 3.8.4

### Patch Changes

- 08329ba2: proxyd: Record redis cache operation latency
- ae112021: proxyd: Request-scoped context for fast batch RPC short-circuiting

## 3.8.3

### Patch Changes

- 160f4c3d: Update docker image to use golang 1.18.0

## 3.8.2

### Patch Changes

- ae18cea1: Don't hit Redis when the out of service interval is zero

## 3.8.1

### Patch Changes

- acf7dbd5: Update to go-ethereum v1.10.16

## 3.8.0

### Minor Changes

- 527448bb: Handle nil responses better

## 3.7.0

### Minor Changes

- 3c2926b1: Add debug cache status header to proxyd responses

## 3.6.0

### Minor Changes

- 096c5f20: proxyd: Allow cached RPCs to be evicted by redis
- 71d64834: Add caching for block-dependent RPCs
- fd2e1523: proxyd: Cache block-dependent RPCs
- 1760613c: Add integration tests and batching

## 3.5.0

### Minor Changes

- 025a3c0d: Add request/response payload size metrics to proxyd
- daf8db0b: cache immutable RPC responses in proxyd
- 8aa89bf3: Add X-Forwarded-For header when proxying RPCs on proxyd

## 3.4.1

### Patch Changes

- 415164e1: Force proxyd build

## 3.4.0

### Minor Changes

- 4b56ed84: Various proxyd fixes

## 3.3.0

### Minor Changes

- 7b7ffd2e: Allows string RPC ids on proxyd

## 3.2.0

### Minor Changes

- 73484138: Adds ability to specify env vars in config

## 3.1.2

### Patch Changes

- 1b79aa62: Release proxyd

## 3.1.1

### Patch Changes

- b8802054: Trigger release of proxyd
- 34fcb277: Bump proxyd to test release build workflow

## 3.1.0

### Minor Changes

- da6138fd: Updated metrics, support local rate limiter

### Patch Changes

- 6c7f483b: Add support for additional SSL certificates in Docker container

## 3.0.0

### Major Changes

- abe231bf: Make endpoints match Geth, better logging

## 2.0.0

### Major Changes

- 6c50098b: Update metrics, support WS
- f827dbda: Brings back the ability to selectively route RPC methods to backend groups

### Minor Changes

- 8cc824e5: Updates proxyd to include additional error metrics.
- 9ba4c5e0: Update metrics, support authenticated endpoints
- 78d0f3f0: Put special errors in a dedicated metric, pass along the content-type header

### Patch Changes

- 6e6a55b1: Canary release

## 1.0.2

### Patch Changes

- b9d2fbee: Trigger releases

## 1.0.1

### Patch Changes

- 893623c9: Trigger patch releases for dockerhub

## 1.0.0

### Major Changes

- 28aabc41: Initial release of RPC proxy daemon
