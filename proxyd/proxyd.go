package proxyd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/semaphore"
)

func SetLogLevel(logLevel slog.Leveler) {
	log.SetDefault(log.NewLogger(slog.NewJSONHandler(
		os.Stdout, &slog.HandlerOptions{Level: logLevel})))
}

func validateClientIPConfig(config *Config) error {
	hops := config.RateLimit.XFFTrustedHops
	if hops != nil && *hops < 0 {
		return errors.New("xff_trusted_hops in rate_limit must be >= 0")
	}
	if hops != nil && config.RateLimit.IPHeaderOverride != "" {
		return errors.New("xff_trusted_hops in rate_limit cannot be combined with ip_header_override")
	}
	// Written so that NaN, which TOML accepts as nan, fails too.
	if rate := config.Server.RequestLogSampleRate; !(rate >= 0 && rate <= 1) {
		return errors.New("request_log_sample_rate in server must be between 0 and 1")
	}
	return nil
}

func validateRateLimitRedisConfig(config *Config) error {
	rl := config.RateLimit.Redis
	if rl.URL == "" {
		if rl.ReadURL != "" || rl.Namespace != "" || rl.RedisCluster || rl.FallbackToMemory {
			return errors.New("rate_limit.redis requires url")
		}
		return nil
	}
	if !config.RateLimit.UseRedis {
		return errors.New("rate_limit.redis requires use_redis = true in rate_limit")
	}
	if rl.ReadURL != "" {
		return errors.New("read_url is not supported in rate_limit.redis")
	}
	if rl.Namespace != "" {
		return errors.New("namespace is not supported in rate_limit.redis")
	}
	return nil
}

func Start(config *Config) (*Server, func(), error) {
	if len(config.Backends) == 0 {
		return nil, nil, errors.New("must define at least one backend")
	}
	if len(config.BackendGroups) == 0 {
		return nil, nil, errors.New("must define at least one backend group")
	}
	if len(config.RPCMethodMappings) == 0 {
		return nil, nil, errors.New("must define at least one RPC method mapping")
	}
	if config.RateLimit.UseAuthAlias && len(config.Authentication) == 0 {
		log.Warn("use_auth_alias is enabled without authentication entries; requests will use IP-based rate limits")
	}

	for authKey := range config.Authentication {
		if authKey == "none" {
			return nil, nil, errors.New("cannot use none as an auth key")
		}
	}

	// redis primary client
	var redisClient redis.UniversalClient
	if config.Redis.URL != "" {
		rURL, err := ReadFromEnvOrConfig(config.Redis.URL)
		if err != nil {
			return nil, nil, err
		}
		redisClient, err = NewRedisClient(rURL, config.Redis.RedisCluster)
		if err != nil {
			return nil, nil, err
		}
		if err := CheckRedisConnection(redisClient); err != nil {
			if config.Redis.FallbackToMemory {
				log.Warn("failed to connect to redis, may fall back to in-memory cache", "err", err)
			} else {
				return nil, nil, err
			}
		}
	}

	// redis read replica client
	// if read endpoint is not set, use primary endpoint
	var redisReadClient = redisClient
	if config.Redis.ReadURL != "" {
		if redisClient == nil {
			return nil, nil, errors.New("must specify a Redis primary URL. only read endpoint is set")
		}
		rURL, err := ReadFromEnvOrConfig(config.Redis.ReadURL)
		if err != nil {
			return nil, nil, err
		}
		redisReadClient, err = NewRedisClient(rURL, config.Redis.RedisCluster)
		if err != nil {
			return nil, nil, err
		}

		if err := CheckRedisConnection(redisClient); err != nil {
			if config.Redis.FallbackToMemory {
				log.Warn("failed to connect to redis, may fall back to in-memory cache", "err", err)
			} else {
				return nil, nil, err
			}
		}
	}

	if err := validateRateLimitRedisConfig(config); err != nil {
		return nil, nil, err
	}

	// The frontend rate limiter uses [rate_limit.redis] when it is set, and the
	// shared [redis] client otherwise.
	rateLimitRedisClient := redisClient
	rateLimitFallbackToMemory := config.Redis.FallbackToMemory
	if config.RateLimit.Redis.URL != "" {
		rURL, err := ReadFromEnvOrConfig(config.RateLimit.Redis.URL)
		if err != nil {
			return nil, nil, err
		}
		rateLimitRedisClient, err = NewRedisClient(rURL, config.RateLimit.Redis.RedisCluster)
		if err != nil {
			return nil, nil, err
		}
		rateLimitFallbackToMemory = rateLimitFallbackToMemory || config.RateLimit.Redis.FallbackToMemory
		if err := CheckRedisConnection(rateLimitRedisClient); err != nil {
			if rateLimitFallbackToMemory {
				log.Warn("failed to connect to rate limit redis, may fall back to in-memory rate limiting", "err", err)
			} else {
				return nil, nil, err
			}
		}
	}

	if rateLimitRedisClient == nil && config.RateLimit.UseRedis {
		return nil, nil, errors.New("must specify a Redis URL if UseRedis is true in rate limit config")
	}

	// While modifying shared globals is a bad practice, the alternative
	// is to clone these errors on every invocation. This is inefficient.
	// We'd also have to make sure that errors.Is and errors.As continue
	// to function properly on the cloned errors.
	if config.RateLimit.ErrorMessage != "" {
		ErrOverRateLimit.Message = config.RateLimit.ErrorMessage
	}
	if config.WhitelistErrorMessage != "" {
		ErrMethodNotWhitelisted.Message = config.WhitelistErrorMessage
	}
	if config.BatchConfig.ErrorMessage != "" {
		ErrTooManyBatchRequests.Message = config.BatchConfig.ErrorMessage
	}

	if err := validateClientIPConfig(config); err != nil {
		return nil, nil, err
	}

	if config.SenderRateLimit.Enabled {
		if config.SenderRateLimit.Limit <= 0 {
			return nil, nil, errors.New("limit in sender_rate_limit must be > 0")
		}
		if time.Duration(config.SenderRateLimit.Interval) < time.Second {
			return nil, nil, errors.New("interval in sender_rate_limit must be >= 1s")
		}
	}

	maxConcurrentRPCs := config.Server.MaxConcurrentRPCs
	var rpcRequestSemaphore *semaphore.Weighted
	if config.Server.DisableConcurrentRequestSemaphore {
		rpcRequestSemaphore = nil
		log.Info("Using unlimited RPC concurrency")
	} else {
		if maxConcurrentRPCs == 0 {
			maxConcurrentRPCs = math.MaxInt64
		}
		rpcRequestSemaphore = semaphore.NewWeighted(maxConcurrentRPCs)
		log.Info("Using max concurrent RPCs of", "maxConcurrentRPCs", maxConcurrentRPCs)
	}

	maxProbeDelay := time.Duration(0)
	backendNames := make([]string, 0)
	backendsByName := make(map[string]*Backend)
	for name, cfg := range config.Backends {
		opts := make([]BackendOpt, 0)

		rpcURL, err := ReadFromEnvOrConfig(cfg.RPCURL)
		if err != nil {
			return nil, nil, err
		}
		wsURL, err := ReadFromEnvOrConfig(cfg.WSURL)
		if err != nil {
			return nil, nil, err
		}
		if rpcURL == "" {
			return nil, nil, fmt.Errorf("must define an RPC URL for backend %s", name)
		}

		if config.BackendOptions.ResponseTimeoutMilliseconds != 0 {
			timeout := millisecondsToDuration(config.BackendOptions.ResponseTimeoutMilliseconds)
			opts = append(opts, WithTimeout(timeout))
		} else if config.BackendOptions.ResponseTimeoutSeconds != 0 {
			timeout := secondsToDuration(config.BackendOptions.ResponseTimeoutSeconds)
			opts = append(opts, WithTimeout(timeout))
		}
		if config.BackendOptions.MaxRetries != 0 {
			opts = append(opts, WithMaxRetries(config.BackendOptions.MaxRetries))
		}
		if config.BackendOptions.MaxResponseSizeBytes != 0 {
			opts = append(opts, WithMaxResponseSize(config.BackendOptions.MaxResponseSizeBytes))
		}
		if config.BackendOptions.OutOfServiceSeconds != 0 {
			opts = append(opts, WithOutOfServiceDuration(secondsToDuration(config.BackendOptions.OutOfServiceSeconds)))
		}
		if config.BackendOptions.MaxDegradedLatencyThreshold > 0 {
			opts = append(opts, WithMaxDegradedLatencyThreshold(time.Duration(config.BackendOptions.MaxDegradedLatencyThreshold)))
		}
		if config.BackendOptions.MaxLatencyThreshold > 0 {
			opts = append(opts, WithMaxLatencyThreshold(time.Duration(config.BackendOptions.MaxLatencyThreshold)))
		}
		if config.BackendOptions.MaxErrorRateThreshold > 0 {
			opts = append(opts, WithMaxErrorRateThreshold(config.BackendOptions.MaxErrorRateThreshold))
		}
		if config.BackendOptions.PollerConcurrencyLimit > 0 {
			opts = append(opts, WithPollerConcurrencyLimit(config.BackendOptions.PollerConcurrencyLimit))
		}
		if config.BackendOptions.HealthWindow > 0 {
			opts = append(opts, WithHealthWindow(time.Duration(config.BackendOptions.HealthWindow)))
		}
		if cfg.MaxRPS != 0 {
			opts = append(opts, WithMaxRPS(cfg.MaxRPS))
		}
		if cfg.MaxWSConns != 0 {
			opts = append(opts, WithMaxWSConns(cfg.MaxWSConns))
		}
		if cfg.Password != "" {
			passwordVal, err := ReadFromEnvOrConfig(cfg.Password)
			if err != nil {
				return nil, nil, err
			}
			opts = append(opts, WithBasicAuth(cfg.Username, passwordVal))
		}
		if cfg.ProbeURL != "" {
			opts = append(opts, WithProbe(cfg.ProbeURL, cfg.ProbeFailureThreshold, cfg.ProbeSuccessThreshold, cfg.ProbePeriodSeconds, cfg.ProbeTimeoutSeconds))
		}

		headers := map[string]string{}
		for headerName, headerValue := range cfg.Headers {
			headerValue, err := ReadFromEnvOrConfig(headerValue)
			if err != nil {
				return nil, nil, err
			}

			headers[headerName] = headerValue
		}
		opts = append(opts, WithHeaders(headers))

		tlsConfig, err := configureBackendTLS(cfg)
		if err != nil {
			return nil, nil, err
		}
		if tlsConfig != nil {
			log.Info("using custom TLS config for backend", "name", name)
			opts = append(opts, WithTLSConfig(tlsConfig))
		}
		if cfg.StripTrailingXFF {
			opts = append(opts, WithStrippedTrailingXFF())
		}
		if cfg.ResponseTimeoutMilliseconds != 0 {
			opts = append(opts, WithTimeout(millisecondsToDuration(cfg.ResponseTimeoutMilliseconds)))
		}
		if cfg.MaxRetries != nil {
			opts = append(opts, WithMaxRetries(*cfg.MaxRetries))
		}
		// Must come after WithTLSConfig.
		if dialTimeoutMs := cfg.DialTimeoutMilliseconds; dialTimeoutMs > 0 {
			opts = append(opts, WithDialTimeout(millisecondsToDuration(dialTimeoutMs)))
		} else if dialTimeoutMs := config.BackendOptions.DialTimeoutMilliseconds; dialTimeoutMs > 0 {
			opts = append(opts, WithDialTimeout(millisecondsToDuration(dialTimeoutMs)))
		}
		opts = append(opts, WithProxydIP(os.Getenv("PROXYD_IP")))
		opts = append(opts, WithSkipIsSyncingCheck(cfg.SkipIsSyncingCheck))
		opts = append(opts, WithSafeBlockDriftThreshold(cfg.SafeBlockDriftThreshold))
		opts = append(opts, WithFinalizedBlockDriftThreshold(cfg.FinalizedBlockDriftThreshold))
		opts = append(opts, WithConsensusSkipPeerCountCheck(cfg.ConsensusSkipPeerCountCheck))
		opts = append(opts, WithConsensusForcedCandidate(cfg.ConsensusForcedCandidate))
		opts = append(opts, WithWeight(cfg.Weight))
		if len(cfg.AllowedStatusCodes) > 0 {
			opts = append(opts, WithAllowedStatusCodes(cfg.AllowedStatusCodes))
		}

		receiptsTarget, err := ReadFromEnvOrConfig(cfg.ConsensusReceiptsTarget)
		if err != nil {
			return nil, nil, err
		}
		receiptsTarget, err = validateReceiptsTarget(receiptsTarget)
		if err != nil {
			return nil, nil, err
		}
		opts = append(opts, WithConsensusReceiptTarget(receiptsTarget))

		back := NewBackend(name, rpcURL, wsURL, rpcRequestSemaphore, opts...)
		backendNames = append(backendNames, name)
		backendsByName[name] = back
		log.Info("configured backend",
			"name", name,
			"backend_names", backendNames,
			"rpc_url", rpcURL,
			"ws_url", wsURL,
			"probe_url", back.probeURL)

		if back.probeSpec != nil {
			// capture the slowest probe
			probeDelay := back.probeSpec.Period*time.Duration(back.probeSpec.FailureThreshold) + back.probeSpec.Timeout
			if probeDelay > maxProbeDelay {
				maxProbeDelay = probeDelay
			}
			// Create and launch probe worker
			// Extract TLS config from backend to ensure consistent TLS validation
			var probeTLSConfig *tls.Config
			if back.client.Transport != nil {
				if transport, ok := back.client.Transport.(*http.Transport); ok {
					probeTLSConfig = transport.TLSClientConfig
				}
			}
			back.ProbeWorker, err = NewProbeWorker(back.Name, back.probeURL, *back.probeSpec, func(healthy bool, msg string) {
				if healthy {
					if !back.IsProbeHealthy() {
						log.Info("backend is now healthy", "name", back.Name)
					}
					back.SetProbeHealth(true)
				} else {
					if back.IsProbeHealthy() {
						log.Info("backend is now unhealthy", "name", back.Name, "msg", msg)
					}
					back.SetProbeHealth(false)
				}
			}, probeTLSConfig)
			if err != nil {
				return nil, nil, err
			}
			// backend healthcheck starts here
			back.ProbeWorker.Start()
		}
	}

	// If any backend is in failed state, we want probe to fail before starting load balancing
	if maxProbeDelay > 0 {
		log.Info("waiting for initial probe run to complete", "delaySeconds", maxProbeDelay.Seconds())
		time.Sleep(maxProbeDelay)
	}

	if config.InteropValidationConfig.Strategy == "" {
		log.Warn("no interop validation strategy provided, using default strategy", "strategy", defaultInteropValidationStrategy)
		config.InteropValidationConfig.Strategy = defaultInteropValidationStrategy
	}

	if config.InteropValidationConfig.Strategy == LegacyFirstSupervisorStrategy {
		log.Warn("interop validation strategy \"first-supervisor\" is deprecated; use \"first-filter\"")
		config.InteropValidationConfig.Strategy = FirstFilterStrategy
	}

	if config.TxValidationMiddlewareConfig.Enabled && config.TxValidationMiddlewareConfig.Endpoint == "" {
		return nil, nil, errors.New("tx_validation_middleware is enabled but no endpoint is configured")
	}

	if config.TxValidationMiddlewareConfig.Enabled {
		apiKey, err := ReadFromEnvOrConfig(config.TxValidationMiddlewareConfig.APIKey)
		if err != nil {
			return nil, nil, err
		}
		config.TxValidationMiddlewareConfig.APIKey = apiKey

		log.Info("tx validation middleware enabled",
			"endpoint", config.TxValidationMiddlewareConfig.Endpoint,
			"methods", config.TxValidationMiddlewareConfig.Methods,
			"api_key_set", apiKey != "",
		)
		if len(config.TxValidationMiddlewareConfig.Methods) == 0 {
			log.Warn("tx_validation_middleware enabled without explicit methods config, using defaults",
				"default_methods", DefaultTxValidationMethods)
		}
	}

	if config.InteropValidationConfig.LoadBalancingUnhealthinessTimeout == 0 && config.InteropValidationConfig.Strategy == HealthAwareLoadBalancingStrategy {
		log.Warn("no interop validation load balancing unhealthiness timeout provided for health aware strategy, using default timeout", "timeout", defaultInteropLoadBalancingUnhealthinessTimeout)
		config.InteropValidationConfig.LoadBalancingUnhealthinessTimeout = defaultInteropLoadBalancingUnhealthinessTimeout
	}

	if config.InteropValidationConfig.ReqSizeLimit == 0 {
		log.Warn("no interop validation request size limit provided, using default size limit", "size_limit", defaultInteropReqSizeLimit)
		config.InteropValidationConfig.ReqSizeLimit = defaultInteropReqSizeLimit
	}

	if config.InteropValidationConfig.AccessListSizeLimit == 0 {
		log.Warn("no interop validation access list size limit provided, using default size limit", "size_limit", defaultInteropAccessListSizeLimit)
		config.InteropValidationConfig.AccessListSizeLimit = defaultInteropAccessListSizeLimit
	}

	if config.InteropValidationConfig.Strategy == AgreementStrategy {
		urlCount := len(config.InteropValidationConfig.Urls)
		if urlCount == 0 {
			// proxyd starts with zero interop-filter urls so it can serve non-interop
			// traffic; any interop executing-message tx is rejected at runtime by the
			// fail-closed preflight check. min_responses is only meaningful with urls.
			log.Warn("agreement interop validation strategy configured with no urls; interop transactions will be rejected (fail closed)")
		} else {
			if config.InteropValidationConfig.MinResponses == 0 {
				log.Warn("no interop validation min_responses provided for agreement strategy, defaulting to unanimity", "min_responses", urlCount)
				config.InteropValidationConfig.MinResponses = urlCount
			}
			if config.InteropValidationConfig.MinResponses < 1 || config.InteropValidationConfig.MinResponses > urlCount {
				return nil, nil, fmt.Errorf("invalid interop validation min_responses: %d (must be between 1 and %d)", config.InteropValidationConfig.MinResponses, urlCount)
			}
		}
	}

	log.Info("configured interop validation urls", "urls", config.InteropValidationConfig.Urls)
	log.Info("configured interop validation strategy", "strategy", config.InteropValidationConfig.Strategy)

	backendGroups := make(map[string]*BackendGroup)
	for bgName, bg := range config.BackendGroups {
		backends := make([]*Backend, 0)
		fallbackBackends := make(map[string]bool)
		fallbackCount := 0
		for _, bName := range bg.Backends {
			if backendsByName[bName] == nil {
				return nil, nil, fmt.Errorf("backend %s is not defined", bName)
			}
			backends = append(backends, backendsByName[bName])

			for _, fb := range bg.Fallbacks {
				if bName == fb {
					fallbackBackends[bName] = true
					log.Info("configured backend as fallback",
						"backend_name", bName,
						"backend_group", bgName,
					)
					fallbackCount++
				}
			}

			if _, ok := fallbackBackends[bName]; !ok {
				fallbackBackends[bName] = false
				log.Info("configured backend as primary",
					"backend_name", bName,
					"backend_group", bgName,
				)
			}
		}

		if fallbackCount != len(bg.Fallbacks) {
			return nil, nil,
				fmt.Errorf(
					"error: number of fallbacks instantiated (%d) did not match configured (%d) for backend group %s",
					fallbackCount, len(bg.Fallbacks), bgName,
				)
		}

		maxBlockRange := bg.ConsensusMaxBlockRange
		if bg.MaxBlockRange > 0 {
			log.Info("Overridding consensus max block range with max block range")
			maxBlockRange = bg.MaxBlockRange
		}

		multicallTimeout := time.Duration(bg.MulticallTimeout)
		if multicallTimeout < 0 {
			return nil, nil, fmt.Errorf("backend group %s: multicall_timeout must be >= 0", bgName)
		}

		backendGroups[bgName] = &BackendGroup{
			Name:                   bgName,
			Backends:               backends,
			WeightedRouting:        bg.WeightedRouting,
			FallbackBackends:       fallbackBackends,
			routingStrategy:        bg.RoutingStrategy,
			multicallRPCErrorCheck: bg.MulticallRPCErrorCheck,
			multicallTimeout:       multicallTimeout,
			maxBlockRange:          maxBlockRange,
		}
	}

	var wsBackendGroup *BackendGroup
	if config.WSBackendGroup != "" {
		wsBackendGroup = backendGroups[config.WSBackendGroup]
		if wsBackendGroup == nil {
			return nil, nil, fmt.Errorf("ws backend group %s does not exist", config.WSBackendGroup)
		}
	}

	if wsBackendGroup == nil && config.Server.WSPort != 0 {
		return nil, nil, fmt.Errorf("a ws port was defined, but no ws group was defined")
	}

	for _, bg := range config.RPCMethodMappings {
		if backendGroups[bg] == nil {
			return nil, nil, fmt.Errorf("undefined backend group %s", bg)
		}
	}

	var resolvedAuth map[string]string

	if config.Authentication != nil {
		resolvedAuth = make(map[string]string)
		for secret, alias := range config.Authentication {
			resolvedSecret, err := ReadFromEnvOrConfig(secret)
			if err != nil {
				return nil, nil, err
			}
			resolvedAuth[resolvedSecret] = alias
		}
	}

	var (
		cache    Cache
		rpcCache RPCCache
	)
	if config.Cache.Enabled {
		ttl := defaultCacheTtl
		if config.Cache.TTL != 0 {
			ttl = time.Duration(config.Cache.TTL)
		}
		newMemCache := func() Cache {
			return newMemoryCache(config.Cache.MemoryMaxBytes, config.Cache.MemoryMaxEntryBytes, ttl)
		}
		if redisClient == nil {
			log.Warn("redis is not configured, using in-memory cache")
			cache = newMemCache()
		} else {
			cache = newRedisCache(redisClient, redisReadClient, config.Redis.Namespace, ttl)

			if config.Redis.FallbackToMemory {
				cache = newFallbackCache(cache, newMemCache())
			}
		}
		rpcCache = newRPCCache(newCacheWithCompression(cache))
	}

	limiterFactory := func(dur time.Duration, max int, prefix string) FrontendRateLimiter {
		if config.RateLimit.UseRedis {
			limiter := NewRedisFrontendRateLimiter(rateLimitRedisClient, dur, max, prefix)

			if rateLimitFallbackToMemory {
				limiter = NewFallbackRateLimiter(
					limiter,
					NewMemoryFrontendRateLimit(dur, max),
				)
			}

			return limiter
		}

		return NewMemoryFrontendRateLimit(dur, max)
	}

	var interopStrategy InteropStrategy

	opts := CommonStrategyOpts(
		WithReqSizeLimit(config.InteropValidationConfig.ReqSizeLimit),
		WithAccessListSizeLimit(config.InteropValidationConfig.AccessListSizeLimit),
		WithChainID(config.InteropValidationConfig.ChainID),
	)

	switch config.InteropValidationConfig.Strategy {
	case FirstFilterStrategy, EmptyStrategy:
		interopStrategy = NewFirstFilterStrategy(
			config.InteropValidationConfig.Urls,
			opts...,
		)
	case MulticallStrategy:
		interopStrategy = NewMulticallStrategy(
			config.InteropValidationConfig.Urls,
			opts...,
		)
	case HealthAwareLoadBalancingStrategy:
		interopStrategy = NewHealthAwareLoadBalancingStrategy(
			config.InteropValidationConfig.Urls,
			config.InteropValidationConfig.LoadBalancingUnhealthinessTimeout,
			opts...,
		)
	case AgreementStrategy:
		interopStrategy = NewAgreementStrategy(
			config.InteropValidationConfig.Urls,
			config.InteropValidationConfig.MinResponses,
			opts...,
		)
	default:
		return nil, nil, fmt.Errorf("invalid interop validating strategy: %s", config.InteropValidationConfig.Strategy)
	}

	// Allow API Keys that bypass rate-limiting.
	var apiKeys []string
	if keys, err := ReadFromEnvOrConfig("$API_KEYS"); err == nil {
		apiKeys = parseCommaSeparatedList(keys)
	}

	srv, err := NewServer(
		backendGroups,
		wsBackendGroup,
		NewStringSetFromStrings(config.WSMethodWhitelist),
		config.RPCMethodMappings,
		config.Server.MaxBodySizeBytes,
		resolvedAuth,
		config.Server.PublicAccess,
		secondsToDuration(config.Server.TimeoutSeconds),
		config.Server.MaxUpstreamBatchSize,
		config.Server.EnableXServedByHeader,
		rpcCache,
		config.RateLimit,
		config.SenderRateLimit,
		config.InteropValidationConfig.RateLimit,
		config.Server.EnableRequestLog,
		config.Server.MaxRequestBodyLogLen,
		config.Server.RequestLogSampleRate,
		config.BatchConfig.MaxSize,
		limiterFactory,
		config.InteropValidationConfig,
		interopStrategy,
		config.Server.EnableTxHashLogging,
		apiKeys,
		config.TxValidationMiddlewareConfig,
		time.Duration(config.Server.GracefulShutdownSeconds)*time.Second,
		config.Server.MaxConcurrentWSRPCs,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("error creating server: %w", err)
	}

	// Construct and assign the monitor before any listener goroutine spawns so
	// the hot path's s.txMonitor read is never concurrent with the write.
	// Start() happens after the consensus loop below: events observed in the
	// window queue in the buffered channel and drain once ingest starts.
	var txMonitor *TxMonitor
	if config.TxMonitor.Enabled {
		txMonitor, err = NewTxMonitor(config.TxMonitor, backendGroups, config.RPCMethodMappings)
		if err != nil {
			return nil, nil, fmt.Errorf("error creating tx monitor: %w", err)
		}
		srv.txMonitor = txMonitor
	}

	// Enable to support browser websocket connections.
	// See https://pkg.go.dev/github.com/gorilla/websocket#hdr-Origin_Considerations
	if config.Server.AllowAllOrigins {
		srv.upgrader.CheckOrigin = func(r *http.Request) bool {
			return true
		}
	}

	if config.Metrics.Enabled {
		addr := fmt.Sprintf("%s:%d", config.Metrics.Host, config.Metrics.Port)
		log.Info("starting metrics server", "addr", addr)
		go func() {
			if err := http.ListenAndServe(addr, promhttp.Handler()); err != nil {
				log.Error("error starting metrics server", "err", err)
			}
		}()
	}

	// To allow integration tests to cleanly come up, wait
	// 10ms to give the below goroutines enough time to
	// encounter an error creating their servers
	errTimer := time.NewTimer(10 * time.Millisecond)

	if config.Server.RPCPort != 0 {
		go func() {
			if err := srv.RPCListenAndServe(config.Server.RPCHost, config.Server.RPCPort); err != nil {
				if errors.Is(err, http.ErrServerClosed) {
					log.Info("RPC server shut down")
					return
				}
				log.Crit("error starting RPC server", "err", err)
			}
		}()
	}

	if config.Server.WSPort != 0 {
		go func() {
			if err := srv.WSListenAndServe(config.Server.WSHost, config.Server.WSPort); err != nil {
				if errors.Is(err, http.ErrServerClosed) {
					log.Info("WS server shut down")
					return
				}
				log.Crit("error starting WS server", "err", err)
			}
		}()
	} else {
		log.Info("WS server not enabled (ws_port is set to 0)")
	}

	for bgName, bg := range backendGroups {
		bgcfg := config.BackendGroups[bgName]

		if !bgcfg.ValidateRoutingStrategy(bgName) {
			log.Crit("Invalid routing strategy provided. Valid options: fallback, multicall, consensus_aware, consensus_aware_consensus_layer \"\"", "name", bgName)
		}

		log.Info("configuring routing strategy for backend_group", "name", bgName, "routing_strategy", bgcfg.RoutingStrategy)

		if bgcfg.RoutingStrategy == MulticallRoutingStrategy {
			log.Info("configured multicall backend_group",
				"name", bgName,
				"multicall_rpc_error_check", bg.multicallRPCErrorCheck,
				"multicall_timeout", bg.multicallTimeout,
			)
			if bg.multicallTimeout > 0 && !bg.multicallRPCErrorCheck {
				log.Warn("multicall_timeout has no effect without multicall_rpc_error_check", "name", bgName)
			}
		}

		if bgcfg.RoutingStrategy == ConsensusAwareRoutingStrategy || bgcfg.RoutingStrategy == ConsensusAwareCLRoutingStrategy {
			log.Info("creating poller for consensus aware backend_group",
				"name", bgName,
				"routing_strategy", bgcfg.RoutingStrategy,
			)

			copts := make([]ConsensusOpt, 0)

			if bgcfg.RoutingStrategy == ConsensusAwareCLRoutingStrategy {
				copts = append(copts, WithCLConsensusMode())
				// Any backend count is permitted, including even/2-node cross-client groups
				// (e.g. op-node + kona-node). An output root disagreement with no majority is
				// not resolved by eviction — consensus halts and serves the last-agreed block
				// until a majority returns (see verifyCLOutputRoots).
				for _, be := range bg.Backends {
					if be.client.Timeout == 0 {
						log.Crit("CL consensus requires a backend timeout; set response_timeout_seconds or response_timeout_milliseconds",
							"backend_group", bgName,
							"backend", be.Name,
						)
					}
				}
				if bgcfg.ConsensusFetchTimeout > 0 {
					log.Warn("consensus_fetch_timeout has no effect on CL consensus groups; output-root fetches are bounded by the backend timeout",
						"backend_group", bgName,
					)
				}
			}
			if bgcfg.ConsensusAsyncHandler == "noop" {
				copts = append(copts, WithAsyncHandler(NewNoopAsyncHandler()))
			}
			if bgcfg.ConsensusBanPeriod > 0 {
				copts = append(copts, WithBanPeriod(time.Duration(bgcfg.ConsensusBanPeriod)))
			}
			if bgcfg.ConsensusMaxUpdateThreshold > 0 {
				copts = append(copts, WithMaxUpdateThreshold(time.Duration(bgcfg.ConsensusMaxUpdateThreshold)))
			}
			if bgcfg.ConsensusMaxBlockLag > 0 {
				copts = append(copts, WithMaxBlockLag(bgcfg.ConsensusMaxBlockLag))
			}
			if bgcfg.ConsensusMinPeerCount > 0 {
				copts = append(copts, WithMinPeerCount(uint64(bgcfg.ConsensusMinPeerCount)))
			}
			if bg.maxBlockRange > 0 {
				copts = append(copts, WithMaxBlockRange(bg.maxBlockRange))
			}
			if bgcfg.ConsensusPollerInterval > 0 {
				copts = append(copts, WithPollerInterval(time.Duration(bgcfg.ConsensusPollerInterval)))
			}
			if bgcfg.ConsensusFetchTimeout > 0 {
				copts = append(copts, WithFetchTimeout(time.Duration(bgcfg.ConsensusFetchTimeout)))
			}
			if bgcfg.ConsensusCLSyncThreshold > 0 {
				copts = append(copts, WithCLSyncThreshold(bgcfg.ConsensusCLSyncThreshold))
			}
			if bgcfg.ConsensusCLHeadL1MaxAge > 0 {
				copts = append(copts, WithCLHeadL1MaxAge(time.Duration(bgcfg.ConsensusCLHeadL1MaxAge)))
			}
			if bgcfg.ConsensusCLOutputRootBanThreshold > 0 {
				copts = append(copts, WithCLOutputRootBanThreshold(bgcfg.ConsensusCLOutputRootBanThreshold))
			}

			for _, be := range bgcfg.Backends {
				if fallback, ok := bg.FallbackBackends[be]; !ok {
					log.Crit("error backend not found in backend fallback configurations", "backend_name", be)
				} else {
					log.Debug("configuring new backend for group", "backend_group", bgName, "backend_name", be, "fallback", fallback)
					RecordBackendGroupFallbacks(bg, be, fallback)
				}
			}

			var tracker ConsensusTracker
			if bgcfg.ConsensusHA {
				if bgcfg.ConsensusHARedis.URL == "" {
					log.Crit("must specify a consensus_ha_redis config when consensus_ha is true")
				}
				topts := make([]RedisConsensusTrackerOpt, 0)
				if bgcfg.ConsensusHALockPeriod > 0 {
					topts = append(topts, WithLockPeriod(time.Duration(bgcfg.ConsensusHALockPeriod)))
				}
				if bgcfg.ConsensusHAHeartbeatInterval > 0 {
					topts = append(topts, WithHeartbeatInterval(time.Duration(bgcfg.ConsensusHAHeartbeatInterval)))
				}
				if bgcfg.ConsensusHAServeLocalWhenStale {
					topts = append(topts, WithServeLocalWhenStale(true))
				}
				haRedisURL, err := ReadFromEnvOrConfig(bgcfg.ConsensusHARedis.URL)
				if err != nil {
					return nil, nil, err
				}
				consensusHARedisClient, err := NewRedisClient(haRedisURL, bgcfg.ConsensusHARedis.RedisCluster)
				if err != nil {
					return nil, nil, err
				}
				if err := CheckRedisConnection(consensusHARedisClient); err != nil {
					return nil, nil, err
				}
				ns := fmt.Sprintf("%s:%s", bgcfg.ConsensusHARedis.Namespace, bg.Name)
				tracker = NewRedisConsensusTracker(context.Background(), consensusHARedisClient, bg, ns, topts...)
				copts = append(copts, WithTracker(tracker))
			}

			bg.Consensus = NewConsensusPoller(bg, copts...)

			if bgcfg.ConsensusHA {
				tracker.(*RedisConsensusTracker).Init()
			}
		}
	}

	if txMonitor != nil {
		txMonitor.Start()
	}

	<-errTimer.C
	log.Info("started proxyd")

	shutdownFunc := func() {
		log.Info("draining proxyd")
		srv.Drain()
		log.Info("stopping probe workers")
		for _, backEnd := range backendsByName {
			if backEnd.ProbeWorker != nil {
				backEnd.ProbeWorker.Stop()
			}
		}
		log.Info("shutting down proxyd")
		srv.Shutdown()
		if txMonitor != nil {
			log.Info("stopping tx monitor")
			txMonitor.Shutdown()
		}
		log.Info("goodbye")
	}

	return srv, shutdownFunc, nil
}

func validateReceiptsTarget(val string) (string, error) {
	if val == "" {
		val = ReceiptsTargetDebugGetRawReceipts
	}
	switch val {
	case ReceiptsTargetDebugGetRawReceipts,
		ReceiptsTargetAlchemyGetTransactionReceipts,
		ReceiptsTargetEthGetTransactionReceipts,
		ReceiptsTargetParityGetTransactionReceipts:
		return val, nil
	default:
		return "", fmt.Errorf("invalid receipts target: %s", val)
	}
}

func secondsToDuration(seconds int) time.Duration {
	return time.Duration(seconds) * time.Second
}

func parseCommaSeparatedList(input string) []string {
	var result []string
	for _, item := range strings.Split(input, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			result = append(result, item)
		}
	}
	return result
}

func millisecondsToDuration(ms int) time.Duration {
	return time.Duration(ms) * time.Millisecond
}

func configureBackendTLS(cfg *BackendConfig) (*tls.Config, error) {
	if cfg.CAFile == "" {
		return nil, nil
	}

	tlsConfig, err := CreateTLSClient(cfg.CAFile)
	if err != nil {
		return nil, err
	}

	if cfg.ClientCertFile != "" && cfg.ClientKeyFile != "" {
		cert, err := ParseKeyPair(cfg.ClientCertFile, cfg.ClientKeyFile)
		if err != nil {
			return nil, err
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}

	return tlsConfig, nil
}
