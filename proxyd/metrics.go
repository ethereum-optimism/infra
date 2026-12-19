package proxyd

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	MetricsNamespace = "proxyd"

	RPCRequestSourceHTTP = "http"
	RPCRequestSourceWS   = "ws"

	BackendProxyd    = "proxyd"
	BackendCache     = "cache"
	SourceClient     = "client"
	SourceBackend    = "backend"
	MethodUnknown    = "unknown"
	MethodNotAllowed = "method_not_allowed"
	// MethodBatch is the method_name label for an HTTP request whose body is a
	// JSON-RPC batch. One request carries many methods, so it cannot take a real one.
	MethodBatch = "<batch>"

	statusCodeOK             = "200"
	statusCodeBadRequest     = "400"
	statusCodeInternal       = "500"
	statusCodeGatewayTimeout = "504"

	// StatusCodeRelayed marks a WS call relayed to the backend whose response
	// cannot be correlated back to the request (eth_subscribe / eth_unsubscribe).
	// Deliberately non-numeric so status_code=~"2.." and status_code=~"5.." can
	// never match it: such a call is neither a success nor a failure.
	StatusCodeRelayed = "relayed"
)

var PayloadSizeBuckets = []float64{100, 500, 1000, 10000, 100000, 1000000, 2500000, 5000000, 7500000, 10000000, 25000000}
var MillisecondDurationBuckets = []float64{1, 10, 50, 100, 500, 1000, 5000, 10000, 100000}

var (
	up = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "up",
		Help:      "Set to 1 when proxyd is running.",
	})

	rpcRequestsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "rpc_requests_total",
		Help:      "Count of total client RPC requests.",
	})

	rpcForwardsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "rpc_forwards_total",
		Help:      "Count of total RPC requests forwarded to each backend.",
	}, []string{
		"auth",
		"backend_name",
		"method_name",
		"source",
	})

	rpcBackendHTTPResponseCodesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "rpc_backend_http_response_codes_total",
		Help:      "Count of total backend responses by HTTP status code.",
	}, []string{
		"auth",
		"backend_name",
		"method_name",
		"status_code",
		"batched",
	})

	rpcInteropFilterChecksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "rpc_interop_filter_checks_total",
		Help:      "Count of total interop filter checks.",
	}, []string{
		"interop_filter_url",
		"http_code",
		"rpc_error_code",
		"strategy",
	})

	interopAgreementOutcomesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "interop_agreement_outcomes_total",
		Help:      "Count of agreement-strategy interop validation outcomes.",
	}, []string{
		"outcome",
	})

	interopAgreementDurationSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "interop_agreement_duration_seconds",
		Help:      "Time taken by the agreement strategy to reach an interop validation verdict.",
		Buckets:   prometheus.DefBuckets,
	}, []string{
		"outcome",
	})

	rpcInteropValidationsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "rpc_interop_validations_total",
		Help:      "Count of interop transactions by auth alias, validation result (passed, filtered, errored, failsafe) and reason.",
	}, []string{
		"auth",
		"result",
		"reason",
		"strategy",
	})

	txValidationResultsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "tx_validation_results_total",
		Help:      "Count of tx validation middleware checks by auth alias, method and result (passed, rejected, error_fail_open, error_fail_closed, missing_verdict_rejected, missing_verdict_allowed, invalid, internal_error).",
	}, []string{
		"auth",
		"method",
		"result",
	})

	txValidationHTTPResponsesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "tx_validation_http_responses_total",
		Help:      "Count of HTTP responses from the tx validation service by status code.",
	}, []string{
		"status_code",
	})

	txValidationDurationSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "tx_validation_duration_seconds",
		Help:      "Time taken by tx validation service calls.",
		Buckets:   prometheus.DefBuckets,
	})

	rpcErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "rpc_errors_total",
		Help:      "Count of total RPC errors.",
	}, []string{
		"auth",
		"backend_name",
		"method_name",
		"error_code",
	})

	rpcSpecialErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "rpc_special_errors_total",
		Help:      "Count of total special RPC errors.",
	}, []string{
		"auth",
		"backend_name",
		"method_name",
		"error_type",
	})

	rpcBackendRequestDurationSumm = promauto.NewSummaryVec(prometheus.SummaryOpts{
		Namespace:  MetricsNamespace,
		Name:       "rpc_backend_request_duration_seconds",
		Help:       "Summary of backend response times broken down by backend and method name.",
		Objectives: map[float64]float64{0.5: 0.05, 0.9: 0.01, 0.95: 0.005, 0.99: 0.001},
	}, []string{
		"backend_name",
		"method_name",
		"batched",
	})

	activeClientWsConnsGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "active_client_ws_conns",
		Help:      "Gauge of active client WS connections.",
	}, []string{
		"auth",
	})

	activeBackendWsConnsGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "active_backend_ws_conns",
		Help:      "Gauge of active backend WS connections.",
	}, []string{
		"backend_name",
	})

	unserviceableRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "unserviceable_requests_total",
		Help:      "Count of total requests that were rejected due to no backends being available.",
	}, []string{
		"auth",
		"request_source",
	})

	httpResponseCodesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "http_response_codes_total",
		Help:      "Count of total HTTP response codes, by auth alias (\"none\" for requests without one, including 401s).",
	}, []string{
		"auth",
		"status_code",
	})

	// clientIPFallbacksTotal counts requests whose IP header was missing, too
	// short or unusable under xff_trusted_hops, so the peer address was used.
	// A steady rate suggests xff_trusted_hops does not match the proxy chain.
	clientIPFallbacksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "client_ip_fallbacks_total",
		Help:      "Count of requests whose client IP fell back to the peer address under xff_trusted_hops.",
	}, []string{
		"reason",
	})

	rpcCallsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "rpc_calls_total",
		Help: "Count of client-initiated JSON-RPC calls by the outcome the client received. " +
			"One increment per call: batch elements are counted individually, as is each WS frame. " +
			"Recorded after retries and failover, so it reflects what the client saw. " +
			"Excludes consensus-poller traffic. " +
			"auth is the caller's [authentication] alias, or \"none\".",
	}, []string{
		"auth",
		"backend_name",
		"method_name",
		"status_code",
		"transport",
	})

	rpcNotificationsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "rpc_notifications_total",
		Help:      "Count of client-bound WS subscription notifications delivered, by auth alias.",
	}, []string{
		"auth",
		"backend_name",
	})

	httpRequestDurationSumm = promauto.NewSummary(prometheus.SummaryOpts{
		Namespace:  MetricsNamespace,
		Name:       "http_request_duration_seconds",
		Help:       "Summary of HTTP request durations, in seconds.",
		Objectives: map[float64]float64{0.5: 0.05, 0.9: 0.01, 0.95: 0.005, 0.99: 0.001},
	})

	// httpRequestByMethodDurationBuckets are SLO latency buckets, in seconds.
	// A histogram so p95/p99 can be aggregated across proxyd replicas. The
	// buckets cover fast local answers through the default 10s RPC timeout,
	// with headroom for a longer configured timeout.
	httpRequestByMethodDurationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

	httpRequestByMethodDurationHist = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "http_request_by_method_duration_seconds",
		Help: "Histogram of HTTP JSON-RPC request durations by method. " +
			"Includes body read, response write; batches use method_name='<batch>', unknowns use 'unknown'. " +
			"Label bounded by rpc_method_mappings. Excludes websockets and /healthz. " +
			"auth is the caller's [authentication] alias, or \"none\" (including 401s).",
		Buckets: httpRequestByMethodDurationBuckets,
	}, []string{
		"auth",
		"method_name",
	})

	wsMessagesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "ws_messages_total",
		Help:      "Count of total websocket messages including protocol control.",
	}, []string{
		"auth",
		"backend_name",
		"source",
	})

	redisErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "redis_errors_total",
		Help:      "Count of total Redis errors.",
	}, []string{
		"source",
	})

	requestPayloadSizesGauge = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "request_payload_sizes",
		Help:      "Histogram of client request payload sizes.",
		Buckets:   PayloadSizeBuckets,
	}, []string{
		"auth",
	})

	responsePayloadSizesGauge = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "response_payload_sizes",
		Help:      "Histogram of client response payload sizes.",
		Buckets:   PayloadSizeBuckets,
	}, []string{
		"auth",
	})

	cacheHitsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "cache_hits_total",
		Help:      "Number of cache hits, by auth alias and method.",
	}, []string{
		"auth",
		"method",
	})

	cacheMissesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "cache_misses_total",
		Help:      "Number of cache misses, by auth alias and method.",
	}, []string{
		"auth",
		"method",
	})

	cacheErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "cache_errors_total",
		Help:      "Number of cache errors, by auth alias and method.",
	}, []string{
		"auth",
		"method",
	})

	memoryCacheOversizedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "memory_cache_oversized_total",
		Help:      "Number of responses not stored in the in-memory cache because they exceeded the per-entry size limit.",
	})

	batchRPCShortCircuitsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "batch_rpc_short_circuits_total",
		Help:      "Count of total batch RPC short-circuits.",
	})

	rpcSpecialErrors = []string{
		"nonce too low",
		"gas price too high",
		"gas price too low",
		"invalid parameters",
		"txpool is full",
		"pool is full",
		"pool overflow",
		"transaction pool is full",
		"insufficient funds",
		"replacement underpriced",
		"replacement transaction underpriced",
		"already known",
		"max initcode size exceeded",
		"insufficient balance",
		"gas limit exceeded",
		"intrinsic gas too low",
	}

	redisCacheDurationSumm = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "redis_cache_duration_milliseconds",
		Help:      "Histogram of Redis command durations, in milliseconds.",
		Buckets:   MillisecondDurationBuckets,
	}, []string{"command"})

	tooManyRequestErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "too_many_request_errors_total",
		Help:      "Count of request timeouts due to too many concurrent RPCs.",
	}, []string{
		"backend_name",
	})

	batchSizeHistogram = promauto.NewHistogram(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "batch_size_summary",
		Help:      "Summary of batch sizes",
		Buckets: []float64{
			1,
			5,
			10,
			25,
			50,
			100,
			500,
		},
	})

	frontendRateLimitTakeErrors = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "rate_limit_take_errors",
		Help:      "Count of errors taking frontend rate limits",
	})

	frontendRateLimitedUniqueKeys = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "frontend_rate_limited_unique_keys",
		Help: "Distinct rate-limit keys (IPs or authenticated aliases) with at least one rejected request in the last completed " +
			"tracking window. Per-instance: summing across replicas may double-count keys that hit more than one replica.",
	})

	frontendRateLimitTrackerOverflowTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "frontend_rate_limit_tracker_overflow_total",
		Help:      "Count of rejected requests whose keys were dropped by the rate-limit tracker because its distinct-key cap was reached.",
	})

	frontendRateLimitedRequestsPerKey = promauto.NewHistogram(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "frontend_rate_limited_requests_per_key",
		Help:      "Distribution of rejected-request counts per rate-limit key (IP or authenticated alias), observed once per key per tracking window.",
		Buckets:   []float64{1, 5, 10, 25, 50, 100, 250, 500, 1000, 5000},
	})

	consensusLatestBlock = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_latest_block",
		Help:      "Consensus latest block",
	}, []string{
		"backend_group_name",
	})

	consensusSafeBlock = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_safe_block",
		Help:      "Consensus safe block",
	}, []string{
		"backend_group_name",
	})

	consensusFinalizedBlock = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_finalized_block",
		Help:      "Consensus finalized block",
	}, []string{
		"backend_group_name",
	})

	consensusHAError = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_ha_error",
		Help:      "Consensus HA error count",
	}, []string{
		"error",
	})

	consensusHALatestBlock = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_ha_latest_block",
		Help:      "Consensus HA latest block",
	}, []string{
		"backend_group_name",
		"leader",
	})

	consensusHASafeBlock = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_ha_safe_block",
		Help:      "Consensus HA safe block",
	}, []string{
		"backend_group_name",
		"leader",
	})

	consensusHAFinalizedBlock = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_ha_finalized_block",
		Help:      "Consensus HA finalized block",
	}, []string{
		"backend_group_name",
		"leader",
	})

	consensusHAServingLocal = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_ha_serving_local",
		Help:      "1 if this instance serves its locally polled consensus state because the shared HA state has not been refreshed within the lock period, 0 otherwise.",
	}, []string{
		"backend_group_name",
	})

	consensusHACLPinL1 = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_ha_cl_pin_l1",
		Help:      "CL pin L1 block number propagated via Redis HA (reported by both leader and follower).",
	}, []string{
		"backend_group_name",
		"leader",
	})

	backendLatestBlockBackend = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_latest_block",
		Help:      "Current latest block observed per backend",
	}, []string{
		"backend_name",
	})

	backendSafeBlockBackend = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_safe_block",
		Help:      "Current safe block observed per backend",
	}, []string{
		"backend_name",
	})

	backendFinalizedBlockBackend = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_finalized_block",
		Help:      "Current finalized block observed per backend",
	}, []string{
		"backend_name",
	})

	backendUnexpectedBlockTagsBackend = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_unexpected_block_tags",
		Help:      "Bool gauge for unexpected block tags",
	}, []string{
		"backend_name",
	})

	consensusGroupCount = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_count",
		Help:      "Consensus group serving traffic count",
	}, []string{
		"backend_group_name",
	})

	consensusGroupFilteredCount = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_filtered_count",
		Help:      "Consensus group filtered out from serving traffic count",
	}, []string{
		"backend_group_name",
	})

	consensusGroupTotalCount = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "group_consensus_total_count",
		Help:      "Total count of candidates to be part of consensus group",
	}, []string{
		"backend_group_name",
	})

	consensusBannedBackends = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_backend_banned",
		Help:      "Bool gauge for banned backends",
	}, []string{
		"backend_name",
	})

	consensusPeerCountBackend = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_backend_peer_count",
		Help:      "Peer count",
	}, []string{
		"backend_name",
	})

	consensusInSyncBackend = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_backend_in_sync",
		Help:      "Bool gauge for backends in sync",
	}, []string{
		"backend_name",
	})

	consensusCLBackendCurrentL1 = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_backend_current_l1",
		Help:      "Current L1 block number that each CL backend has derived up to (current_l1.number from optimism_syncStatus).",
	}, []string{"backend_name"})

	consensusCLGroupPinL1 = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_group_pin_l1",
		Help:      "The current_l1 block number of the pin backend whose optimism_syncStatus response is being served to clients.",
	}, []string{"backend_group_name", "backend_name"})

	consensusCLSyncStatusCacheHitTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_sync_status_cache_hit_total",
		Help:      "Count of optimism_syncStatus requests served from the pin-backend cache.",
	}, []string{"backend_group_name"})

	consensusCLSyncStatusCacheMissTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_sync_status_cache_miss_total",
		Help:      "Count of optimism_syncStatus requests that fell through to a backend (cache not yet populated).",
	}, []string{"backend_group_name"})

	consensusCLNoPinCandidateTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_no_pin_candidate_total",
		Help:      "Count of poll cycles where no valid pin candidate was found (all backends below monotonicity floor or have no body).",
	}, []string{"backend_group_name"})

	consensusCLBackendL1Lag = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_backend_l1_lag",
		Help:      "L1 block lag for CL (op-node) backends (head_l1 - current_l1)",
	}, []string{
		"backend_name",
	})

	consensusCLBackendL1LagHistogram = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_backend_l1_lag_histogram",
		Help:      "Distribution of L1 block lag across CL (op-node) backends (head_l1 - current_l1)",
		Buckets:   []float64{0, 1, 2, 5, 10, 20, 50, 100},
	}, []string{
		"backend_name",
	})

	consensusCLBackendL1Stale = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_backend_l1_stale",
		Help:      "Bool gauge for CL backends with a stale L1 head timestamp",
	}, []string{
		"backend_name",
	})

	consensusCLBackendLocalSafeBlock = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_backend_local_safe_block",
		Help:      "Current local_safe_l2 block observed per CL (op-node) backend",
	}, []string{
		"backend_name",
	})

	consensusCLGroupLocalSafeBlock = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_group_local_safe_block",
		Help:      "Consensus local_safe_l2 block for the CL (op-node) backend group",
	}, []string{
		"backend_group_name",
	})

	// Per-reason CL ban counters. All follow the pattern consensus_cl_ban_*_total
	// so they can be queried together with a single regex: proxyd_consensus_cl_ban_.*_total
	consensusCLBanNotHealthyTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_ban_not_healthy_total",
		Help:      "Count of CL backend bans due to backend failing health check.",
	}, []string{"backend_name"})

	consensusCLBanUnexpectedBlockTagsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_ban_unexpected_block_tags_total",
		Help:      "Count of CL backend bans due to unexpected block tag ordering (latest/safe/finalized drift).",
	}, []string{"backend_name"})

	consensusCLBanInteropSafeGtLocalSafeTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_ban_interop_safe_gt_local_safe_total",
		Help:      "Count of CL backend bans due to safe_l2 advancing ahead of local_safe_l2 (interop violation).",
	}, []string{"backend_name"})

	consensusCLBanOutputRootMismatchTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_ban_output_root_mismatch_total",
		Help:      "Count of CL backend bans due to output root disagreement with the majority at the consensus safe block.",
	}, []string{"backend_name"})

	consensusCLBanOutputRootTimeoutTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_ban_output_root_timeout_total",
		Help:      "Count of CL backend bans due to repeated optimism_outputAtBlock fetch timeouts.",
	}, []string{"backend_name"})

	// consensusCLOutputRootDisagreementTotal fires once per backend that is found to
	// disagree on the output root, regardless of whether a ban was issued (mismatch with
	// majority) or a tie was detected (no majority). Use backend_name to identify which
	// backend(s) are producing a divergent root.
	// Query all disagreements with: proxyd_consensus_cl_output_root_disagreement_total
	consensusCLOutputRootDisagreementTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_output_root_disagreement_total",
		Help:      "Count of output root disagreement events per backend. Incremented for every backend whose output root does not match the rest of the group, whether or not a ban was issued.",
	}, []string{"backend_name"})

	// consensusCLHalted is a bool gauge that is set to 1 while a CL backend group is halted
	// because its backends disagree on the output root with no majority to resolve the split.
	// While halted, consensus does not advance — the group serves the last-agreed block.
	// It auto-clears to 0 once a majority returns. Alert on this gauge == 1: a halt signals a
	// potential chain split or derivation divergence requiring manual intervention.
	consensusCLHalted = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_halted",
		Help:      "Bool gauge: 1 while a CL backend group is halted on an unresolvable output root split (no majority), 0 otherwise.",
	}, []string{"backend_group_name"})

	// consensusCLHaltTotal counts how many consensus cycles entered the halted state, for
	// incident frequency tracking and rate alerting.
	consensusCLHaltTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_cl_halt_total",
		Help:      "Count of consensus cycles halted due to an unresolvable output root split (no majority).",
	}, []string{"backend_group_name"})

	consensusUpdateDelayBackend = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "consensus_backend_update_delay",
		Help:      "Delay (ms) for backend update",
	}, []string{
		"backend_name",
	})

	avgLatencyBackend = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_avg_latency",
		Help:      "Average latency per backend",
	}, []string{
		"backend_name",
	})

	degradedBackends = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_degraded",
		Help:      "Bool gauge for degraded backends",
	}, []string{
		"backend_name",
	})

	networkErrorRateBackend = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_error_rate",
		Help:      "Request error rate per backend",
	}, []string{
		"backend_name",
	})

	healthyPrimaryCandidates = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "healthy_candidates",
		Help:      "Record the number of healthy primary candidates",
	}, []string{
		"backend_group_name",
	})

	backendGroupFallbackBackend = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_group_fallback_backenend",
		Help:      "Bool gauge for if a backend is a fallback for a backend group",
	}, []string{
		"backend_group",
		"backend_name",
		"fallback",
	})

	backendGroupMulticallCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_group_multicall_request_counter",
		Help:      "Record the amount of multicall requests",
	}, []string{
		"backend_group",
		"backend_name",
	})

	backendGroupMulticallCompletionCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_group_multicall_completion_counter",
		Help:      "Record the amount of completed multicall requests",
	}, []string{
		"backend_group",
		"backend_name",
		"error",
	})

	backendGroupMulticallTimeoutsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_group_multicall_timeouts_total",
		Help:      "Count of multicall requests where multicall_timeout returned an RPC error reply instead of waiting for the remaining backends",
	}, []string{
		"backend_group",
	})

	backendGroupMulticallSkippedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_group_multicall_skipped_total",
		Help:      "Count of backends skipped by multicall because they were unhealthy",
	}, []string{
		"backend_group",
		"backend_name",
	})

	backendProbeHealthy = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_probe_healthy",
		Help:      "Bool gauge for backend probe health status (1 = healthy, 0 = unhealthy)",
	}, []string{
		"backend_name",
	})

	backendProbeChecksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_probe_checks_total",
		Help:      "Count of backend probe checks by result",
	}, []string{
		"backend_name",
		"result",
	})

	backendProbeDurationHist = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "backend_probe_duration_seconds",
		Help:      "Histogram of backend probe durations",
		Buckets:   []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{
		"backend_name",
	})

	txmonInclusionBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 10, 20, 30, 45, 60}

	txmonInclusionLatency = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "txmon_inclusion_latency_seconds",
		Help:      "Latency from successful eth_sendRawTransaction forward to first sighting, by source (block or subblock stream).",
		Buckets:   txmonInclusionBuckets,
	}, []string{
		"source", // block | subblock
		"backend_group",
	})

	txmonSubblockToBlock = promauto.NewHistogram(prometheus.HistogramOpts{
		Namespace: MetricsNamespace,
		Name:      "txmon_subblock_to_block_seconds",
		Help:      "Gap between a tx's subblock preconfirmation and its block inclusion (eventual consistency of the user experience).",
		Buckets:   txmonInclusionBuckets,
	})

	txmonTimeoutsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "txmon_timeouts_total",
		Help:      "Count of forwarded txs never seen in a block within inclusion_timeout.",
	}, []string{
		"backend_group",
	})

	txmonDroppedEventsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "txmon_dropped_events_total",
		Help:      "Count of tx observations dropped by the monitor (never blocks ingestion).",
	}, []string{
		"reason", // channel_full | map_full
	})

	// Pre-bound so the hot-path drop branch stays lock-free (WithLabelValues
	// takes a lock resolving the label set on every call).
	txmonDroppedChannelFull = txmonDroppedEventsTotal.WithLabelValues("channel_full")
	txmonDroppedMapFull     = txmonDroppedEventsTotal.WithLabelValues("map_full")

	txmonPending = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: MetricsNamespace,
		Name:      "txmon_pending",
		Help:      "Number of txs currently awaiting block inclusion.",
	})

	txmonStreamDisconnectsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: MetricsNamespace,
		Name:      "txmon_stream_disconnects_total",
		Help:      "Count of subblocks websocket stream disconnects.",
	})
)

func RecordUp() {
	up.Set(1)
}

func RecordRedisError(source string) {
	redisErrorsTotal.WithLabelValues(source).Inc()
}

func RecordRPCError(ctx context.Context, backendName, method string, err error) {
	rpcErr, ok := err.(*RPCErr)
	var code int
	if ok {
		MaybeRecordSpecialRPCError(ctx, backendName, method, rpcErr)
		code = rpcErr.Code
	} else {
		code = -1
	}

	rpcErrorsTotal.WithLabelValues(GetAuthCtx(ctx), backendName, method, strconv.Itoa(code)).Inc()
}

func RecordWSMessage(ctx context.Context, backendName, source string) {
	wsMessagesTotal.WithLabelValues(GetAuthCtx(ctx), backendName, source).Inc()
}

func RecordUnserviceableRequest(ctx context.Context, source string) {
	unserviceableRequestsTotal.WithLabelValues(GetAuthCtx(ctx), source).Inc()
}

func RecordRPCForward(ctx context.Context, backendName, method, source string) {
	rpcForwardsTotal.WithLabelValues(GetAuthCtx(ctx), backendName, method, source).Inc()
}

func MaybeRecordSpecialRPCError(ctx context.Context, backendName, method string, rpcErr *RPCErr) {
	errMsg := strings.ToLower(rpcErr.Message)
	for _, errStr := range rpcSpecialErrors {
		if strings.Contains(errMsg, errStr) {
			rpcSpecialErrorsTotal.WithLabelValues(GetAuthCtx(ctx), backendName, method, errStr).Inc()
			return
		}
	}
}

func RecordRequestPayloadSize(ctx context.Context, payloadSize int) {
	requestPayloadSizesGauge.WithLabelValues(GetAuthCtx(ctx)).Observe(float64(payloadSize))
}

func RecordResponsePayloadSize(ctx context.Context, payloadSize int) {
	responsePayloadSizesGauge.WithLabelValues(GetAuthCtx(ctx)).Observe(float64(payloadSize))
}

func RecordCacheHit(ctx context.Context, method string) {
	cacheHitsTotal.WithLabelValues(authLabel(ctx), method).Inc()
}

func RecordCacheMiss(ctx context.Context, method string) {
	cacheMissesTotal.WithLabelValues(authLabel(ctx), method).Inc()
}

func RecordCacheError(ctx context.Context, method string) {
	cacheErrorsTotal.WithLabelValues(authLabel(ctx), method).Inc()
}

// RecordHTTPResponseCode records the HTTP status written to the client.
func RecordHTTPResponseCode(ctx context.Context, statusCode string) {
	httpResponseCodesTotal.WithLabelValues(authLabel(ctx), statusCode).Inc()
}

// recordTxValidationResult records one tx validation middleware outcome.
func recordTxValidationResult(ctx context.Context, method, result string) {
	txValidationResultsTotal.WithLabelValues(authLabel(ctx), method, result).Inc()
}

// authLabel returns the auth label value for per-caller metrics: the
// [authentication] alias of the caller's key, or "none". A nil ctx (the request
// was rejected before its context was built) is "none". The value is always a
// configured alias, never the key itself, so its cardinality is bounded by config.
func authLabel(ctx context.Context) string {
	if ctx == nil {
		return "none"
	}
	return GetAuthCtx(ctx)
}

func RecordMemoryCacheOversized() {
	memoryCacheOversizedTotal.Inc()
}

func RecordBatchSize(size int) {
	batchSizeHistogram.Observe(float64(size))
}

var nonAlphanumericRegex = regexp.MustCompile(`[^a-zA-Z ]+`)

func RecordGroupConsensusError(group *BackendGroup, label string, err error) {
	errClean := nonAlphanumericRegex.ReplaceAllString(err.Error(), "")
	errClean = strings.ReplaceAll(errClean, " ", "_")
	errClean = strings.ReplaceAll(errClean, "__", "_")
	label = fmt.Sprintf("%s.%s", label, errClean)
	consensusHAError.WithLabelValues(label).Inc()
}

func RecordGroupConsensusHALatestBlock(group *BackendGroup, leader string, blockNumber hexutil.Uint64) {
	consensusHALatestBlock.WithLabelValues(group.Name, leader).Set(float64(blockNumber))
}

func RecordGroupConsensusHASafeBlock(group *BackendGroup, leader string, blockNumber hexutil.Uint64) {
	consensusHASafeBlock.WithLabelValues(group.Name, leader).Set(float64(blockNumber))
}

func RecordGroupConsensusHAFinalizedBlock(group *BackendGroup, leader string, blockNumber hexutil.Uint64) {
	consensusHAFinalizedBlock.WithLabelValues(group.Name, leader).Set(float64(blockNumber))
}

func RecordGroupConsensusHACLPinL1(group *BackendGroup, leader string, l1Num uint64) {
	consensusHACLPinL1.WithLabelValues(group.Name, leader).Set(float64(l1Num))
}

func RecordGroupConsensusHAServingLocal(group *BackendGroup, servingLocal bool) {
	consensusHAServingLocal.WithLabelValues(group.Name).Set(boolToFloat64(servingLocal))
}

func RecordGroupConsensusLatestBlock(group *BackendGroup, blockNumber hexutil.Uint64) {
	consensusLatestBlock.WithLabelValues(group.Name).Set(float64(blockNumber))
}

func RecordGroupConsensusSafeBlock(group *BackendGroup, blockNumber hexutil.Uint64) {
	consensusSafeBlock.WithLabelValues(group.Name).Set(float64(blockNumber))
}

func RecordGroupConsensusFinalizedBlock(group *BackendGroup, blockNumber hexutil.Uint64) {
	consensusFinalizedBlock.WithLabelValues(group.Name).Set(float64(blockNumber))
}

func RecordGroupConsensusCount(group *BackendGroup, count int) {
	consensusGroupCount.WithLabelValues(group.Name).Set(float64(count))
}

func RecordGroupConsensusFilteredCount(group *BackendGroup, count int) {
	consensusGroupFilteredCount.WithLabelValues(group.Name).Set(float64(count))
}

func RecordGroupTotalCount(group *BackendGroup, count int) {
	consensusGroupTotalCount.WithLabelValues(group.Name).Set(float64(count))
}

func RecordBackendLatestBlock(b *Backend, blockNumber hexutil.Uint64) {
	backendLatestBlockBackend.WithLabelValues(b.Name).Set(float64(blockNumber))
}

func RecordBackendSafeBlock(b *Backend, blockNumber hexutil.Uint64) {
	backendSafeBlockBackend.WithLabelValues(b.Name).Set(float64(blockNumber))
}

func RecordBackendFinalizedBlock(b *Backend, blockNumber hexutil.Uint64) {
	backendFinalizedBlockBackend.WithLabelValues(b.Name).Set(float64(blockNumber))
}

func RecordBackendUnexpectedBlockTags(b *Backend, unexpected bool) {
	backendUnexpectedBlockTagsBackend.WithLabelValues(b.Name).Set(boolToFloat64(unexpected))
}

func RecordConsensusBackendBanned(b *Backend, banned bool) {
	consensusBannedBackends.WithLabelValues(b.Name).Set(boolToFloat64(banned))
}

func RecordHealthyCandidates(b *BackendGroup, candidates int) {
	healthyPrimaryCandidates.WithLabelValues(b.Name).Set(float64(candidates))
}

func RecordConsensusBackendPeerCount(b *Backend, peerCount uint64) {
	consensusPeerCountBackend.WithLabelValues(b.Name).Set(float64(peerCount))
}

func RecordConsensusBackendInSync(b *Backend, inSync bool) {
	consensusInSyncBackend.WithLabelValues(b.Name).Set(boolToFloat64(inSync))
}

func RecordCLBackendCurrentL1(b *Backend, blockNumber uint64) {
	consensusCLBackendCurrentL1.WithLabelValues(b.Name).Set(float64(blockNumber))
}

func RecordCLGroupPinL1(group *BackendGroup, pinBackend *Backend, blockNumber uint64) {
	consensusCLGroupPinL1.WithLabelValues(group.Name, pinBackend.Name).Set(float64(blockNumber))
}

func RecordCLSyncStatusCacheHit(group *BackendGroup) {
	consensusCLSyncStatusCacheHitTotal.WithLabelValues(group.Name).Inc()
}

func RecordCLSyncStatusCacheMiss(group *BackendGroup) {
	consensusCLSyncStatusCacheMissTotal.WithLabelValues(group.Name).Inc()
}

func RecordCLNoPinCandidate(group *BackendGroup) {
	consensusCLNoPinCandidateTotal.WithLabelValues(group.Name).Inc()
}

func RecordCLBackendL1Lag(b *Backend, lag uint64) {
	consensusCLBackendL1Lag.WithLabelValues(b.Name).Set(float64(lag))
	consensusCLBackendL1LagHistogram.WithLabelValues(b.Name).Observe(float64(lag))
}

func RecordCLBackendL1Stale(b *Backend, stale bool) {
	consensusCLBackendL1Stale.WithLabelValues(b.Name).Set(boolToFloat64(stale))
}

func RecordCLBackendLocalSafeBlock(b *Backend, blockNumber hexutil.Uint64) {
	consensusCLBackendLocalSafeBlock.WithLabelValues(b.Name).Set(float64(blockNumber))
}

func RecordCLGroupLocalSafeBlock(group *BackendGroup, blockNumber hexutil.Uint64) {
	consensusCLGroupLocalSafeBlock.WithLabelValues(group.Name).Set(float64(blockNumber))
}

func RecordCLOutputRootDisagreement(b *Backend) {
	consensusCLOutputRootDisagreementTotal.WithLabelValues(b.Name).Inc()
}

// RecordCLConsensusHalted updates the halted gauge for a group: 1 when halted, 0 otherwise.
// When halted is true it also increments the halt counter; the counter therefore rises once
// per halted consensus cycle, not once per transition into the halted state.
func RecordCLConsensusHalted(group *BackendGroup, halted bool) {
	if halted {
		consensusCLHalted.WithLabelValues(group.Name).Set(1)
		consensusCLHaltTotal.WithLabelValues(group.Name).Inc()
	} else {
		consensusCLHalted.WithLabelValues(group.Name).Set(0)
	}
}

func RecordCLBanNotHealthy(b *Backend) {
	consensusCLBanNotHealthyTotal.WithLabelValues(b.Name).Inc()
}

func RecordCLBanUnexpectedBlockTags(b *Backend) {
	consensusCLBanUnexpectedBlockTagsTotal.WithLabelValues(b.Name).Inc()
}

func RecordCLBanInteropSafeGtLocalSafe(b *Backend) {
	consensusCLBanInteropSafeGtLocalSafeTotal.WithLabelValues(b.Name).Inc()
}

func RecordCLBanOutputRootMismatch(b *Backend) {
	consensusCLBanOutputRootMismatchTotal.WithLabelValues(b.Name).Inc()
}

func RecordCLBanOutputRootTimeout(b *Backend) {
	consensusCLBanOutputRootTimeoutTotal.WithLabelValues(b.Name).Inc()
}

func RecordConsensusBackendUpdateDelay(b *Backend, lastUpdate time.Time) {
	// avoid recording the delay for the first update
	if lastUpdate.IsZero() {
		return
	}
	delay := time.Since(lastUpdate)
	consensusUpdateDelayBackend.WithLabelValues(b.Name).Set(float64(delay.Milliseconds()))
}

func RecordBackendNetworkLatencyAverageSlidingWindow(b *Backend, avgLatency time.Duration) {
	avgLatencyBackend.WithLabelValues(b.Name).Set(float64(avgLatency.Milliseconds()))
	degradedBackends.WithLabelValues(b.Name).Set(boolToFloat64(b.IsDegraded()))
}

func RecordBackendNetworkErrorRateSlidingWindow(b *Backend, rate float64) {
	networkErrorRateBackend.WithLabelValues(b.Name).Set(rate)
}

func RecordBackendGroupFallbacks(bg *BackendGroup, name string, fallback bool) {
	backendGroupFallbackBackend.WithLabelValues(bg.Name, name, strconv.FormatBool(fallback)).Set(boolToFloat64(fallback))
}

func RecordBackendGroupMulticallRequest(bg *BackendGroup, backendName string) {
	backendGroupMulticallCounter.WithLabelValues(bg.Name, backendName).Inc()
}

func RecordBackendGroupMulticallCompletion(bg *BackendGroup, backendName string, error string) {
	backendGroupMulticallCompletionCounter.WithLabelValues(bg.Name, backendName, error).Inc()
}

func RecordBackendGroupMulticallTimeout(bg *BackendGroup) {
	backendGroupMulticallTimeoutsTotal.WithLabelValues(bg.Name).Inc()
}

func RecordBackendGroupMulticallSkipped(bg *BackendGroup, backendName string) {
	backendGroupMulticallSkippedTotal.WithLabelValues(bg.Name, backendName).Inc()
}

func RecordBackendProbeHealthy(backendName string, healthy bool) {
	backendProbeHealthy.WithLabelValues(backendName).Set(boolToFloat64(healthy))
}

func RecordBackendProbeCheck(backendName string, success bool) {
	result := "failure"
	if success {
		result = "success"
	}
	backendProbeChecksTotal.WithLabelValues(backendName, result).Inc()
}

func RecordBackendProbeDuration(backendName string, duration time.Duration) {
	backendProbeDurationHist.WithLabelValues(backendName).Observe(duration.Seconds())
}

func boolToFloat64(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// statusCodeForRPCRes derives the HTTP-equivalent status code for a single
// JSON-RPC response, for per-call metrics.
//
// An error with HTTPErrorCode == 0 is, in the common case, a backend that
// answered HTTP 200 while carrying a JSON-RPC error: doForward stamps
// HTTPErrorCode only when the upstream status was non-200. Those are
// request-level faults ("already known", "nonce too low", "execution reverted")
// and MUST map to 400, not 500 — reporting them as 5xx would burn the error-rate
// SLO on routine client errors.
//
// doForward is not the only writer. HTTPErrorCode is also set on proxyd's own
// error table (backend.go) and, notably, on interop-filter failures:
// ParseInteropError and interop_strategy.go copy the interop filter backend's
// raw upstream HTTP status through verbatim. So the status_code label domain is
// not proxyd's fixed table alone — it is that table plus whatever status the
// filter emits (bounded by HTTP's 100-599, so label cardinality stays bounded,
// but the values are partly sourced from a remote service). Those calls are
// recorded with backend_name="proxyd", because the filter round-trip happens in
// prepareRPCForForward before any backend is selected; an operator paging on
// backend_name="proxyd" with a 5xx should treat the interop filter as a
// candidate cause alongside proxyd itself.
func statusCodeForRPCRes(res *RPCRes) string {
	if res == nil {
		// Should not happen; a nil response slot is an internal failure.
		return statusCodeInternal
	}
	if !res.IsError() {
		return statusCodeOK
	}
	if res.Error.HTTPErrorCode != 0 {
		return strconv.Itoa(res.Error.HTTPErrorCode)
	}
	return statusCodeBadRequest
}

// RecordHTTPRequestByMethodDuration records an HTTP JSON-RPC request duration.
// ctx may be nil when the request was rejected before its context was built.
func RecordHTTPRequestByMethodDuration(ctx context.Context, method string, d time.Duration) {
	if method == "" {
		method = MethodUnknown
	}
	httpRequestByMethodDurationHist.WithLabelValues(authLabel(ctx), method).Observe(d.Seconds())
}

// RecordRPCCall records one client-initiated JSON-RPC call and the outcome the
// client received. Callers must pass a method name already bounded by
// Server.metricMethodName or WSProxier.metricMethodName — never a raw
// client-supplied method string, which is unbounded label cardinality.
func RecordRPCCall(ctx context.Context, backendName, method, statusCode, transport string) {
	if backendName == "" {
		backendName = BackendProxyd
	}
	if method == "" {
		method = MethodUnknown
	}
	rpcCallsTotal.WithLabelValues(authLabel(ctx), backendName, method, statusCode, transport).Inc()
}

// RecordRPCNotification records one client-bound WS subscription notification.
func RecordRPCNotification(ctx context.Context, backendName string) {
	if backendName == "" {
		backendName = BackendProxyd
	}
	rpcNotificationsTotal.WithLabelValues(authLabel(ctx), backendName).Inc()
}

// recordRPCCalls records one call per element of a handled request set. Slots
// whose response was never filled — an early return aborted the request set —
// are recorded with fallbackStatus, which must match the status the HTTP handler
// goes on to write to the client.
func recordRPCCalls(ctx context.Context, responses []*RPCRes, methods, backends []string, transport, fallbackStatus string) {
	for i := range responses {
		status := fallbackStatus
		if responses[i] != nil {
			status = statusCodeForRPCRes(responses[i])
		}
		RecordRPCCall(ctx, backends[i], methods[i], status, transport)
	}
}

// recordRPCCallsAll records every call in a request set with the same status,
// ignoring any per-element responses computed so far. Use it on exits where the
// whole set failed wholesale and the client received a single error envelope
// rather than any per-element results — e.g. cache hits or forwarded minibatches
// from earlier loop iterations that succeeded before a later iteration aborted
// the whole request. Those per-element outcomes never reached the client and
// must not be reported as successes just because their slot was filled.
func recordRPCCallsAll(ctx context.Context, methods, backends []string, transport, statusCode string) {
	for i := range methods {
		RecordRPCCall(ctx, backends[i], methods[i], statusCode, transport)
	}
}

// deadlineShortCircuitStatus returns the status the HTTP handler goes on to write
// to the client when handleBatchRPC short-circuits on an expired context.
//
// HandleRPC maps context.DeadlineExceeded to ErrGatewayTimeout (504) on the batch
// path only. The single-request path has no DeadlineExceeded case and falls
// through to ErrInternal (500). Recording 504 on both would report a timeout the
// client never saw for single requests — the divergence lives here so it has one
// definition and a test.
func deadlineShortCircuitStatus(isBatch bool) string {
	if isBatch {
		return statusCodeGatewayTimeout
	}
	return statusCodeInternal
}

// backendNameFromServedBy extracts the backend name from a servedBy string,
// which ForwardRequestToBackendGroup formats as "<group>/<backend>". Falls back
// to BackendProxyd so the label is never empty.
func backendNameFromServedBy(servedBy string) string {
	if i := strings.LastIndex(servedBy, "/"); i >= 0 {
		servedBy = servedBy[i+1:]
	}
	if servedBy == "" {
		return BackendProxyd
	}
	return servedBy
}

const (
	agreementOutcomeAccept            = "accept"
	agreementOutcomeRejectAgreed      = "reject_agreed"
	agreementOutcomeRejectDisagree    = "reject_disagreement"
	agreementOutcomeRejectQuorumUnmet = "reject_quorum_not_reached"
	agreementOutcomeRejectFailsafe    = "reject_failsafe"
)

// recordAgreementOutcome classifies an agreement-strategy decision and records
// the corresponding outcome counter and verdict duration. A failsafe
// short-circuit is recorded as reject_failsafe regardless of the verdict tallies
// collected so far. start marks the beginning of the interop filter fan-out, so the
// recorded duration is the time spent fanning out to and waiting on the endpoints.
func recordAgreementOutcome(ctx context.Context, valid, invalid, minResponses int, failsafe bool, start time.Time) {
	duration := time.Since(start)
	var outcome string
	switch {
	case failsafe:
		outcome = agreementOutcomeRejectFailsafe
	case valid+invalid < minResponses:
		outcome = agreementOutcomeRejectQuorumUnmet
	case invalid == 0:
		outcome = agreementOutcomeAccept
	case valid == 0:
		outcome = agreementOutcomeRejectAgreed
	default:
		outcome = agreementOutcomeRejectDisagree
	}
	interopAgreementOutcomesTotal.WithLabelValues(outcome).Inc()
	interopAgreementDurationSeconds.WithLabelValues(outcome).Observe(duration.Seconds())
	log.Debug(
		"interop agreement outcome",
		"req_id", GetReqID(ctx),
		"outcome", outcome,
		"valid", valid,
		"invalid", invalid,
		"min_responses", minResponses,
		"duration", duration,
	)
}
