package proxyd

import (
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/log"
)

type ServerConfig struct {
	RPCHost           string `toml:"rpc_host"`
	RPCPort           int    `toml:"rpc_port"`
	WSHost            string `toml:"ws_host"`
	WSPort            int    `toml:"ws_port"`
	MaxBodySizeBytes  int64  `toml:"max_body_size_bytes"`
	MaxConcurrentRPCs int64  `toml:"max_concurrent_rpcs"`
	// MaxConcurrentWSRPCs limits concurrent mapped RPCs handled over a single WS connection.
	MaxConcurrentWSRPCs int64 `toml:"max_concurrent_ws_rpcs"`
	// DisableConcurrentRequestSemaphore=true allows unlimited concurrent RPC requests. This takes precedence over MaxConcurrentRPCs.
	DisableConcurrentRequestSemaphore bool   `toml:"disable_concurrent_request_semaphore"`
	LogLevel                          string `toml:"log_level"`

	// TimeoutSeconds specifies the maximum time spent serving an HTTP request. Note that isn't used for websocket connections
	TimeoutSeconds int `toml:"timeout_seconds"`

	MaxUpstreamBatchSize int `toml:"max_upstream_batch_size"`

	EnableRequestLog     bool `toml:"enable_request_log"`
	MaxRequestBodyLogLen int  `toml:"max_request_body_log_len"`
	// RequestLogSampleRate is the fraction of HTTP requests, in [0, 1], logged at
	// info as a one-line summary (client IP, method, status code). Unlike
	// EnableRequestLog, it never logs request bodies.
	RequestLogSampleRate  float64 `toml:"request_log_sample_rate"`
	EnablePprof           bool    `toml:"enable_pprof"`
	EnableXServedByHeader bool    `toml:"enable_served_by_header"`
	AllowAllOrigins       bool    `toml:"allow_all_origins"`
	PublicAccess          bool    `toml:"public_access"`
	EnableTxHashLogging   bool    `toml:"enable_tx_hash_logging"`

	// GracefulShutdownSeconds is the duration to wait during drain before shutting down.
	// Defaults to 0 (no drain delay). Set to a positive value to enable graceful drain.
	GracefulShutdownSeconds int `toml:"graceful_shutdown_seconds"`
}

type CacheConfig struct {
	Enabled bool         `toml:"enabled"`
	TTL     TOMLDuration `toml:"ttl"`
}

type RedisConfig struct {
	// If `redis_cluster = true`, you can specify url string for multi-node cluster:
	//    "redis://<user>:<password>@<host>:<port>?addr=<host2>:<port2>&addr=<host3>:<port3>"
	// OR "rediss://<user>:<password>@<host>:<port>?addr=<host2>:<port2>&addr=<host3>:<port3>"
	//
	// Otherwise, it is also possible to specify single url for Redis cluster with proxy support.
	URL              string `toml:"url"`
	Namespace        string `toml:"namespace"`
	ReadURL          string `toml:"read_url"`
	FallbackToMemory bool   `toml:"fallback_to_memory"`
	RedisCluster     bool   `toml:"redis_cluster"`
}

type MetricsConfig struct {
	Enabled bool   `toml:"enabled"`
	Host    string `toml:"host"`
	Port    int    `toml:"port"`
}

type RateLimitConfig struct {
	UseRedis         bool                                `toml:"use_redis"`
	UseAuthAlias     bool                                `toml:"use_auth_alias"`
	BaseRate         int                                 `toml:"base_rate"`
	BaseInterval     TOMLDuration                        `toml:"base_interval"`
	ExemptOrigins    []string                            `toml:"exempt_origins"`
	ExemptUserAgents []string                            `toml:"exempt_user_agents"`
	ErrorMessage     string                              `toml:"error_message"`
	MethodOverrides  map[string]*RateLimitMethodOverride `toml:"method_overrides"`
	IPHeaderOverride string                              `toml:"ip_header_override"`
	// XFFTrustedHops is the number of trailing IP header entries appended by
	// trusted proxies. The client IP is the entry immediately left of them, so 0
	// takes the rightmost entry. Unset keeps the leftmost entry.
	XFFTrustedHops *int                             `toml:"xff_trusted_hops"`
	AliasOverrides map[string]*AliasRateLimitConfig `toml:"alias_overrides"`
}

type RateLimitMethodOverride struct {
	Limit    int          `toml:"limit"`
	Interval TOMLDuration `toml:"interval"`
	Global   bool         `toml:"global"`
}

type AliasRateLimitConfig struct {
	BaseRate          *int                                     `toml:"base_rate"`
	BaseInterval      *TOMLDuration                            `toml:"base_interval"`
	InfiniteRateLimit bool                                     `toml:"infinite_rate_limit"`
	MethodOverrides   map[string]*AliasRateLimitMethodOverride `toml:"method_overrides"`
}

type AliasRateLimitMethodOverride struct {
	Limit             *int          `toml:"limit"`
	Interval          *TOMLDuration `toml:"interval"`
	InfiniteRateLimit bool          `toml:"infinite_rate_limit"`
}

type TOMLDuration time.Duration

func (t *TOMLDuration) UnmarshalText(b []byte) error {
	d, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}

	*t = TOMLDuration(d)
	return nil
}

type BackendOptions struct {
	// Deprecated: Use ResponseTimeoutMilliseconds instead. Note this field will be overridden if `ResponseTimeoutMilliseconds` is also set.
	ResponseTimeoutSeconds      int          `toml:"response_timeout_seconds"`
	ResponseTimeoutMilliseconds int          `toml:"response_timeout_milliseconds"`
	MaxResponseSizeBytes        int64        `toml:"max_response_size_bytes"`
	MaxRetries                  int          `toml:"max_retries"`
	OutOfServiceSeconds         int          `toml:"out_of_service_seconds"`
	MaxDegradedLatencyThreshold TOMLDuration `toml:"max_degraded_latency_threshold"`
	MaxLatencyThreshold         TOMLDuration `toml:"max_latency_threshold"`
	MaxErrorRateThreshold       float64      `toml:"max_error_rate_threshold"`
	// Max TCP connect time to a backend; 0 keeps Go's 30s default.
	DialTimeoutMilliseconds int `toml:"dial_timeout_milliseconds"`
}

type BackendConfig struct {
	Username         string            `toml:"username"`
	Password         string            `toml:"password"`
	RPCURL           string            `toml:"rpc_url"`
	WSURL            string            `toml:"ws_url"`
	WSPort           int               `toml:"ws_port"`
	MaxRPS           int               `toml:"max_rps"`
	MaxWSConns       int               `toml:"max_ws_conns"`
	CAFile           string            `toml:"ca_file"`
	ClientCertFile   string            `toml:"client_cert_file"`
	ClientKeyFile    string            `toml:"client_key_file"`
	StripTrailingXFF bool              `toml:"strip_trailing_xff"`
	Headers          map[string]string `toml:"headers"`

	ProbeFailureThreshold int    `toml:"probe_failure_threshold"`
	ProbeSuccessThreshold int    `toml:"probe_success_threshold"`
	ProbePeriodSeconds    int    `toml:"probe_period_seconds"`
	ProbeTimeoutSeconds   int    `toml:"probe_timeout_seconds"`
	ProbeURL              string `toml:"probe_url"`

	Weight int `toml:"weight"`

	SkipIsSyncingCheck          bool `toml:"skip_is_syncing_check"`
	ResponseTimeoutMilliseconds int  `toml:"response_timeout_milliseconds"`
	MaxRetries                  *int `toml:"max_retries"`
	DialTimeoutMilliseconds     int  `toml:"dial_timeout_milliseconds"` // overrides backend.dial_timeout_milliseconds

	SafeBlockDriftThreshold      uint64 `toml:"safe_block_drift_threshold"`
	FinalizedBlockDriftThreshold uint64 `toml:"finalized_block_drift_threshold"`

	ConsensusSkipPeerCountCheck bool   `toml:"consensus_skip_peer_count"`
	ConsensusForcedCandidate    bool   `toml:"consensus_forced_candidate"`
	ConsensusReceiptsTarget     string `toml:"consensus_receipts_target"`
	AllowedStatusCodes          []int  `toml:"allowed_status_codes"`
}

type BackendsConfig map[string]*BackendConfig

type RoutingStrategy string

func (b *BackendGroupConfig) ValidateRoutingStrategy(bgName string) bool {

	// If Consensus Aware is Set and Routing RoutingStrategy is populated fail
	if b.ConsensusAware && b.RoutingStrategy != "" {
		log.Warn("consensus_aware is now deprecated, please use routing_strategy = consensus_aware")
		log.Crit("Exiting consensus_aware and routing strategy are mutually exclusive, they cannot both be defined")
	}

	// If Consensus Aware is Set set RoutingStrategy to consensus_aware
	if b.ConsensusAware {
		b.RoutingStrategy = ConsensusAwareRoutingStrategy
		log.Info("consensus_aware is now deprecated, please use routing_strategy = consenus_aware in the future")
	}

	switch b.RoutingStrategy {
	case ConsensusAwareRoutingStrategy:
		return true
	case ConsensusAwareCLRoutingStrategy:
		return true
	case MulticallRoutingStrategy:
		return true
	case FallbackRoutingStrategy:
		return true
	case "":
		log.Info("Empty routing strategy provided for backend_group, using fallback strategy ", "name", bgName)
		b.RoutingStrategy = FallbackRoutingStrategy
		return true
	default:
		return false
	}
}

const (
	ConsensusAwareRoutingStrategy   RoutingStrategy = "consensus_aware"
	ConsensusAwareCLRoutingStrategy RoutingStrategy = "consensus_aware_consensus_layer"
	MulticallRoutingStrategy        RoutingStrategy = "multicall"
	FallbackRoutingStrategy         RoutingStrategy = "fallback"
)

type BackendGroupConfig struct {
	Backends []string `toml:"backends"`

	WeightedRouting bool `toml:"weighted_routing"`

	RoutingStrategy RoutingStrategy `toml:"routing_strategy"`

	MulticallRPCErrorCheck bool `toml:"multicall_rpc_error_check"`

	/*
		Deprecated: Use routing_strategy config to create a consensus_aware proxyd instance
	*/
	ConsensusAware          bool         `toml:"consensus_aware"`
	ConsensusAsyncHandler   string       `toml:"consensus_handler"`
	ConsensusPollerInterval TOMLDuration `toml:"consensus_poller_interval"`
	ConsensusFetchTimeout   TOMLDuration `toml:"consensus_fetch_timeout"` // default 5s; EL consensus only

	ConsensusBanPeriod          TOMLDuration `toml:"consensus_ban_period"`
	ConsensusMaxUpdateThreshold TOMLDuration `toml:"consensus_max_update_threshold"`
	ConsensusMaxBlockLag        uint64       `toml:"consensus_max_block_lag"`
	ConsensusMaxBlockRange      uint64       `toml:"consensus_max_block_range"`
	ConsensusMinPeerCount       int          `toml:"consensus_min_peer_count"`
	// Will set Max Block Range for non-consensus eth_getLogs and eth_newFilter
	// Will override consensus_max_block_range if consensus_max_block range is also set
	MaxBlockRange uint64 `toml:"max_block_range"`

	// consensus_cl_sync_threshold is the maximum number of L1 blocks a CL (op-node) backend
	// may lag behind the network's head_l1 before it is considered out of sync and excluded
	// from the consensus group. Computed as head_l1.number - current_l1.number.
	// Default: 10 (~2 minutes at 12s L1 block time). Only applies when
	// routing_strategy = "consensus_aware_consensus_layer".
	ConsensusCLSyncThreshold uint64 `toml:"consensus_cl_sync_threshold"`

	// consensus_cl_head_l1_max_age is the maximum age of a CL backend's head_l1 timestamp
	// before the backend is considered stale and excluded from the consensus group.
	// A backend whose L1 head is older than this duration has likely lost its L1 connection.
	// Default: 5m. Set to 0 to disable the age check. Only applies when
	// routing_strategy = "consensus_aware_consensus_layer".
	ConsensusCLHeadL1MaxAge TOMLDuration `toml:"consensus_cl_head_l1_max_age"`

	// consensus_cl_output_root_ban_threshold is the number of consecutive per-cycle
	// optimism_outputAtBlock timeouts before a CL backend is banned. The counter resets
	// to 0 on any successful fetch. Default: 3. Only applies when
	// routing_strategy = "consensus_aware_consensus_layer".
	ConsensusCLOutputRootBanThreshold uint `toml:"consensus_cl_output_root_ban_threshold"`

	ConsensusHA                  bool         `toml:"consensus_ha"`
	ConsensusHAHeartbeatInterval TOMLDuration `toml:"consensus_ha_heartbeat_interval"`
	ConsensusHALockPeriod        TOMLDuration `toml:"consensus_ha_lock_period"`
	ConsensusHARedis             RedisConfig  `toml:"consensus_ha_redis"`
	// consensus_ha_serve_local_when_stale serves this instance's locally polled
	// consensus state when its copy of the shared HA state has not been refreshed
	// for longer than consensus_ha_lock_period (e.g. it cannot reach Redis),
	// instead of the frozen shared state. Instances may then disagree on the head.
	// Default: false.
	ConsensusHAServeLocalWhenStale bool `toml:"consensus_ha_serve_local_when_stale"`

	Fallbacks []string `toml:"fallbacks"`
}

type BackendGroupsConfig map[string]*BackendGroupConfig

type MethodMappingsConfig map[string]string

type BatchConfig struct {
	MaxSize      int    `toml:"max_size"`
	ErrorMessage string `toml:"error_message"`
}

// SenderRateLimitConfig configures the sender-based rate limiter
// for eth_sendRawTransaction requests.
// To enable pre-eip155 transactions, add '0' to allowed_chain_ids.
type SenderRateLimitConfig struct {
	Enabled         bool
	Interval        TOMLDuration
	Limit           int
	AllowedChainIds []*big.Int `toml:"allowed_chain_ids"`
}

// TxMonitorConfig configures the passive transaction-UX monitor: it observes
// successfully forwarded eth_sendRawTransaction hashes and measures latency
// until they appear in a block (and, optionally, in the subblocks stream).
// Purely observational — never blocks or affects tx ingestion.
type TxMonitorConfig struct {
	Enabled bool `toml:"enabled"`
	// BlockPollURL is an explicit RPC endpoint for block polling. When empty,
	// the monitor polls through a proxyd backend group instead (see
	// BlockPollBackendGroup).
	BlockPollURL string `toml:"block_poll_url"`
	// BlockPollBackendGroup names the backend group to poll blocks from when
	// BlockPollURL is empty. Defaults to the group mapped for
	// eth_getBlockByNumber, falling back to eth_sendRawTransaction's group.
	BlockPollBackendGroup string `toml:"block_poll_backend_group"`
	// SubblocksWSURL enables the subblocks preconfirmation watcher when set.
	SubblocksWSURL string `toml:"subblocks_ws_url"`
	// InclusionTimeout evicts pending txs and counts a timeout. Default 60s.
	InclusionTimeout TOMLDuration `toml:"inclusion_timeout"`
	// MaxPending caps the in-memory pending map. Default 10000.
	MaxPending int `toml:"max_pending"`
	// PollInterval is the block poll cadence. Default 1s.
	PollInterval TOMLDuration `toml:"poll_interval"`
}

// TrafficTapConfig configures the traffic tap: an opt-in exporter that sends
// records of what proxyd saw (client calls, backend exchanges, consensus
// changes) to an HTTP collector. Purely observational — recording is a
// non-blocking enqueue into a bounded queue, and a full queue drops and counts
// the record instead of waiting. Zero values mean the documented default.
type TrafficTapConfig struct {
	Enabled bool `toml:"enabled"`
	// SinkURL is the collector endpoint records are POSTed to. Required when
	// enabled. Reads from the environment when prefixed with $.
	SinkURL string `toml:"sink_url"`
	// Instance names this proxyd in every record. Default: the hostname.
	Instance string `toml:"instance"`

	// QueueMaxRecords and QueueMaxBytes bound the queue between the request
	// path and the tap's goroutine. Defaults 65536 records and 64 MiB.
	QueueMaxRecords int   `toml:"queue_max_records"`
	QueueMaxBytes   int64 `toml:"queue_max_bytes"`
	// A batch is sent when it reaches BatchMaxRecords or BatchMaxBytes
	// (uncompressed), or FlushInterval after its first record. Defaults 1000
	// records, 1 MiB and 250ms.
	BatchMaxRecords int          `toml:"batch_max_records"`
	BatchMaxBytes   int          `toml:"batch_max_bytes"`
	FlushInterval   TOMLDuration `toml:"flush_interval"`
	// HeartbeatInterval: a heartbeat record is sent when nothing else was
	// sent for this long. Default 1s.
	HeartbeatInterval TOMLDuration `toml:"heartbeat_interval"`

	// SinkTimeout bounds one POST. Default 5s.
	SinkTimeout TOMLDuration `toml:"sink_timeout"`
	// A failed batch is retried with exponential backoff starting at
	// RetryBackoff (capped at 2s), at most RetryMaxAttempts times in total and
	// within RetryMaxDuration, then dropped and reported in a gap record.
	// Defaults 5 attempts, 15s and 100ms.
	RetryMaxAttempts int          `toml:"retry_max_attempts"`
	RetryMaxDuration TOMLDuration `toml:"retry_max_duration"`
	RetryBackoff     TOMLDuration `toml:"retry_backoff"`
	// Gzip compresses request bodies (Content-Encoding: gzip). Default true.
	Gzip *bool `toml:"gzip"`

	// RequestMethods selects the client methods that get request records.
	// ["*"] records every method; empty records none.
	RequestMethods []string `toml:"request_methods"`
	// ClientAttempts records every HTTP exchange with a backend made for
	// client traffic (retries, failover hops, multicall legs).
	ClientAttempts bool `toml:"client_attempts"`
	// PollerAttempts records every HTTP exchange the consensus pollers make.
	PollerAttempts bool `toml:"poller_attempts"`
	// Consensus records a consensus-aware group's view whenever it changes.
	Consensus bool `toml:"consensus"`

	// ParamsMode and ResultMode choose how params and results are recorded:
	// "full", "identity" or "none". Defaults "full" and "identity".
	ParamsMode string `toml:"params_mode"`
	ResultMode string `toml:"result_mode"`
	// MaxBodyBytes caps a "full" value; larger values are replaced by their
	// sha256 and size. Default 262144.
	MaxBodyBytes int `toml:"max_body_bytes"`

	// ShutdownTimeout bounds sending what is queued, then the stop record, on
	// shutdown. Default 5s.
	ShutdownTimeout TOMLDuration `toml:"shutdown_timeout"`
}

type Config struct {
	WSBackendGroup               string                       `toml:"ws_backend_group"`
	Server                       ServerConfig                 `toml:"server"`
	Cache                        CacheConfig                  `toml:"cache"`
	Redis                        RedisConfig                  `toml:"redis"`
	Metrics                      MetricsConfig                `toml:"metrics"`
	RateLimit                    RateLimitConfig              `toml:"rate_limit"`
	BackendOptions               BackendOptions               `toml:"backend"`
	Backends                     BackendsConfig               `toml:"backends"`
	BatchConfig                  BatchConfig                  `toml:"batch"`
	Authentication               map[string]string            `toml:"authentication"`
	BackendGroups                BackendGroupsConfig          `toml:"backend_groups"`
	RPCMethodMappings            map[string]string            `toml:"rpc_method_mappings"`
	WSMethodWhitelist            []string                     `toml:"ws_method_whitelist"`
	WhitelistErrorMessage        string                       `toml:"whitelist_error_message"`
	SenderRateLimit              SenderRateLimitConfig        `toml:"sender_rate_limit"`
	InteropValidationConfig      InteropValidationConfig      `toml:"interop_validation"`
	TxValidationMiddlewareConfig TxValidationMiddlewareConfig `toml:"tx_validation_middleware"`
	TxMonitor                    TxMonitorConfig              `toml:"tx_monitor"`
	TrafficTap                   TrafficTapConfig             `toml:"traffic_tap"`
}

type InteropValidationConfig struct {
	Urls                              []string                  `toml:"urls"`
	Strategy                          InteropValidationStrategy `toml:"strategy"`
	ChainID                           uint64                    `toml:"chain_id"`
	LoadBalancingUnhealthinessTimeout time.Duration             `toml:"load_balancing_unhealthiness_timeout"`
	ReqSizeLimit                      int                       `toml:"req_size_limit"`
	AccessListSizeLimit               int                       `toml:"access_list_size_limit"`
	RateLimit                         SenderRateLimitConfig     `toml:"sender_rate_limit"`
	// MinResponses is the quorum required by the agreement strategy: the number
	// of definitive verdicts that must be collected before deciding. Defaults to
	// len(Urls) (unanimity) when unset.
	MinResponses int `toml:"min_responses"`
}

type InteropValidationStrategy string

const (
	EmptyStrategy                    InteropValidationStrategy = ""
	FirstFilterStrategy              InteropValidationStrategy = "first-filter"
	MulticallStrategy                InteropValidationStrategy = "multicall"
	HealthAwareLoadBalancingStrategy InteropValidationStrategy = "health-aware-load-balancing"
	AgreementStrategy                InteropValidationStrategy = "agreement"

	// LegacyFirstSupervisorStrategy is the pre-rename name for FirstFilterStrategy,
	// accepted for config backwards compatibility.
	LegacyFirstSupervisorStrategy InteropValidationStrategy = "first-supervisor"
)

func ReadFromEnvOrConfig(value string) (string, error) {
	if strings.HasPrefix(value, "$") {
		envValue := os.Getenv(strings.TrimPrefix(value, "$"))
		if envValue == "" {
			return "", fmt.Errorf("config env var %s not found", value)
		}
		return envValue, nil
	}

	if strings.HasPrefix(value, "\\") {
		return strings.TrimPrefix(value, "\\"), nil
	}

	return value, nil
}
