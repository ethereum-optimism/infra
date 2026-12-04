package proxyd

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum-optimism/optimism/op-core/predeploys"
	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/cors"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

const (
	ContextKeyAuth                                  = "authorization"
	ContextKeyReqID                                 = "req_id"
	ContextKeyXForwardedFor                         = "x_forwarded_for"
	ContextKeyClientIP                              = "client_ip"
	ContextKeyOpTxProxyAuth                         = "op_txproxy_auth"
	ContextKeyInteropValidationStrategy             = "interop_validation_strategy"
	ContextKeyReqReceivedAt                         = "req_received_at"
	DefaultOpTxProxyAuthHeader                      = "X-Optimism-Signature"
	DefaultMaxBatchRPCCallsLimit                    = 100
	MaxBatchRPCCallsHardLimit                       = 1000
	cacheStatusHdr                                  = "X-Proxyd-Cache-Status"
	defaultRPCTimeout                               = 10 * time.Second
	defaultBodySizeLimit                            = 256 * opt.KiB
	defaultWSHandshakeTimeout                       = 10 * time.Second
	defaultWSReadTimeout                            = 2 * time.Minute
	defaultWSWriteTimeout                           = 10 * time.Second
	defaultMaxConcurrentWSRPCs                      = 100
	defaultCacheTtl                                 = 1 * time.Hour
	maxRequestBodyLogLen                            = 2000
	defaultMaxUpstreamBatchSize                     = 10
	defaultRateLimitHeader                          = "X-Forwarded-For"
	maxRateLimitTrackerKeys                         = 50_000
	defaultInteropValidationStrategy                = AgreementStrategy
	defaultInteropReqSizeLimit                      = 128 * opt.KiB
	defaultInteropAccessListSizeLimit               = 192 // 64 accesses x 3 keys: op-reth's and op-interop-filter's limit
	defaultInteropLoadBalancingUnhealthinessTimeout = 10 * time.Second
)

var emptyArrayResponse = json.RawMessage("[]")

type Server struct {
	BackendGroups           map[string]*BackendGroup
	wsBackendGroup          *BackendGroup
	wsMethodWhitelist       *StringSet
	rpcMethodMappings       map[string]string
	maxBodySize             int64
	enableRequestLog        bool
	maxRequestBodyLogLen    int
	authenticatedPaths      map[string]string
	timeout                 time.Duration
	maxUpstreamBatchSize    int
	maxBatchSize            int
	enableServedByHeader    bool
	upgrader                *websocket.Upgrader
	mainLim                 FrontendRateLimiter
	overrideLims            map[string]FrontendRateLimiter
	authLims                *limiterSet
	aliasLims               map[string]*limiterSet
	rateLimitTracker        *rateLimitTracker
	senderLim               FrontendRateLimiter
	interopSenderLim        FrontendRateLimiter
	allowedChainIds         []*big.Int
	limExemptOrigins        []*regexp.Regexp
	limExemptUserAgents     []*regexp.Regexp
	limExemptKeys           []string
	globallyLimitedMethods  map[string]bool
	rpcServer               *http.Server
	wsServer                *http.Server
	cache                   RPCCache
	srvMu                   sync.Mutex
	rateLimitHeader         string
	xffTrustedHops          *int
	requestLogSampleRate    float64
	interopValidatingConfig InteropValidationConfig
	interopStrategy         InteropStrategy
	publicAccess            bool
	enableTxHashLogging     bool
	maxConcurrentWSRPCs     int64

	enableTxValidation       bool
	txValidationFn           TxValidationFunc
	txValidationEndpoint     string
	txValidationMethods      TxValidationMethodSet
	txValidationClient       *TxValidationClient
	txValidationFailOpen     bool
	txValidationAllowMissing bool
	txFilter                 *TxFilter
	txMonitor                *TxMonitor
	tap                      *Tap
	isDraining               atomic.Bool
	gracefulShutdownDuration time.Duration
}

type limiterFunc func(method string) bool

type limiterFactoryFunc func(dur time.Duration, max int, prefix string) FrontendRateLimiter

func NewServer(
	backendGroups map[string]*BackendGroup,
	wsBackendGroup *BackendGroup,
	wsMethodWhitelist *StringSet,
	rpcMethodMappings map[string]string,
	maxBodySize int64,
	authenticatedPaths map[string]string,
	publicAccess bool,
	timeout time.Duration,
	maxUpstreamBatchSize int,
	enableServedByHeader bool,
	cache RPCCache,
	rateLimitConfig RateLimitConfig,
	senderRateLimitConfig SenderRateLimitConfig,
	interopSenderRateLimitConfig SenderRateLimitConfig,
	enableRequestLog bool,
	maxRequestBodyLogLen int,
	requestLogSampleRate float64,
	maxBatchSize int,
	limiterFactory limiterFactoryFunc,
	interopValidatingConfig InteropValidationConfig,
	interopStrategy InteropStrategy,
	enableTxHashLogging bool,
	limExemptKeys []string,
	txValidationConfig TxValidationMiddlewareConfig,
	gracefulShutdownDuration time.Duration,
	maxConcurrentWSRPCs int64,
) (*Server, error) {
	if cache == nil {
		cache = &NoopRPCCache{}
	}

	if maxBodySize == 0 {
		maxBodySize = defaultBodySizeLimit
	}

	if timeout == 0 {
		timeout = defaultRPCTimeout
	}

	if maxUpstreamBatchSize == 0 {
		maxUpstreamBatchSize = defaultMaxUpstreamBatchSize
	}

	if maxBatchSize == 0 {
		maxBatchSize = DefaultMaxBatchRPCCallsLimit
	}

	if maxBatchSize > MaxBatchRPCCallsHardLimit {
		maxBatchSize = MaxBatchRPCCallsHardLimit
	}
	if maxConcurrentWSRPCs == 0 {
		maxConcurrentWSRPCs = defaultMaxConcurrentWSRPCs
	}

	limExemptOrigins := make([]*regexp.Regexp, 0)
	limExemptUserAgents := make([]*regexp.Regexp, 0)
	for _, origin := range rateLimitConfig.ExemptOrigins {
		pattern, err := regexp.Compile(origin)
		if err != nil {
			return nil, err
		}
		limExemptOrigins = append(limExemptOrigins, pattern)
	}
	for _, agent := range rateLimitConfig.ExemptUserAgents {
		pattern, err := regexp.Compile(agent)
		if err != nil {
			return nil, err
		}
		limExemptUserAgents = append(limExemptUserAgents, pattern)
	}

	var mainLim FrontendRateLimiter
	if rateLimitConfig.BaseRate > 0 {
		mainLim = limiterFactory(time.Duration(rateLimitConfig.BaseInterval), rateLimitConfig.BaseRate, "main")
	} else {
		mainLim = NoopFrontendRateLimiter
	}

	// Separate limiters keep aliases isolated from client-supplied IP keys.
	var authLims *limiterSet
	if rateLimitConfig.UseAuthAlias {
		authLims = &limiterSet{base: NoopFrontendRateLimiter, methods: make(map[string]FrontendRateLimiter)}
		if rateLimitConfig.BaseRate > 0 {
			authLims.base = limiterFactory(time.Duration(rateLimitConfig.BaseInterval), rateLimitConfig.BaseRate, "auth_alias:main")
		}
	}

	overrideLims := make(map[string]FrontendRateLimiter)
	globalMethodLims := make(map[string]bool)
	for method, override := range rateLimitConfig.MethodOverrides {
		overrideLims[method] = limiterFactory(time.Duration(override.Interval), override.Limit, method)
		if authLims != nil {
			authLims.methods[method] = limiterFactory(time.Duration(override.Interval), override.Limit, "auth_alias:"+method)
		}

		if override.Global {
			globalMethodLims[method] = true
		}
	}

	aliases := make(map[string]bool, len(authenticatedPaths))
	for _, alias := range authenticatedPaths {
		aliases[alias] = true
	}
	aliasLims, err := newAliasLimiters(rateLimitConfig, authLims, aliases, limiterFactory)
	if err != nil {
		return nil, err
	}

	var senderLim FrontendRateLimiter
	if senderRateLimitConfig.Enabled {
		senderLim = limiterFactory(time.Duration(senderRateLimitConfig.Interval), senderRateLimitConfig.Limit, "senders")
	}

	var interopSenderLim FrontendRateLimiter
	if interopSenderRateLimitConfig.Enabled {
		interopSenderLim = limiterFactory(time.Duration(interopSenderRateLimitConfig.Interval), interopSenderRateLimitConfig.Limit, "interop_senders")
	}

	rateLimitHeader := defaultRateLimitHeader
	if rateLimitConfig.IPHeaderOverride != "" {
		rateLimitHeader = rateLimitConfig.IPHeaderOverride
	}

	var tracker *rateLimitTracker
	if rateLimitConfig.BaseRate > 0 || len(overrideLims) > 0 || len(aliasLims) > 0 {
		window := time.Duration(rateLimitConfig.BaseInterval)
		if window <= 0 {
			window = time.Minute
		}
		tracker = newRateLimitTracker(maxRateLimitTrackerKeys)
		tracker.Start(window)
	}

	var txValidationMethods TxValidationMethodSet
	if len(txValidationConfig.Methods) == 0 {
		txValidationMethods = defaultTxValidationMethods()
		if txValidationConfig.Enabled {
			log.Warn("tx_validation_middleware enabled without explicit methods config, using defaults",
				"default_methods", DefaultTxValidationMethods)
		}
	} else {
		txValidationMethods = NewTxValidationMethodSet(txValidationConfig.Methods)
	}

	txValidationClient := NewTxValidationClient(txValidationConfig)

	txValidationFailOpen := true
	if txValidationConfig.FailOpen != nil {
		txValidationFailOpen = *txValidationConfig.FailOpen
	}

	srv := &Server{
		BackendGroups:        backendGroups,
		wsBackendGroup:       wsBackendGroup,
		wsMethodWhitelist:    wsMethodWhitelist,
		rpcMethodMappings:    rpcMethodMappings,
		maxBodySize:          maxBodySize,
		authenticatedPaths:   authenticatedPaths,
		publicAccess:         publicAccess,
		timeout:              timeout,
		maxUpstreamBatchSize: maxUpstreamBatchSize,
		enableServedByHeader: enableServedByHeader,
		cache:                cache,
		enableRequestLog:     enableRequestLog,
		maxRequestBodyLogLen: maxRequestBodyLogLen,
		maxBatchSize:         maxBatchSize,
		upgrader: &websocket.Upgrader{
			HandshakeTimeout: defaultWSHandshakeTimeout,
		},
		mainLim:                  mainLim,
		overrideLims:             overrideLims,
		authLims:                 authLims,
		aliasLims:                aliasLims,
		rateLimitTracker:         tracker,
		globallyLimitedMethods:   globalMethodLims,
		senderLim:                senderLim,
		interopSenderLim:         interopSenderLim,
		allowedChainIds:          senderRateLimitConfig.AllowedChainIds,
		limExemptOrigins:         limExemptOrigins,
		limExemptUserAgents:      limExemptUserAgents,
		limExemptKeys:            limExemptKeys,
		rateLimitHeader:          rateLimitHeader,
		xffTrustedHops:           rateLimitConfig.XFFTrustedHops,
		requestLogSampleRate:     requestLogSampleRate,
		interopValidatingConfig:  interopValidatingConfig,
		interopStrategy:          interopStrategy,
		enableTxHashLogging:      enableTxHashLogging,
		maxConcurrentWSRPCs:      maxConcurrentWSRPCs,
		enableTxValidation:       txValidationConfig.Enabled,
		txValidationFn:           txValidationClient.Validate,
		txValidationEndpoint:     txValidationConfig.Endpoint,
		txValidationMethods:      txValidationMethods,
		txValidationClient:       txValidationClient,
		txValidationFailOpen:     txValidationFailOpen,
		txValidationAllowMissing: txValidationConfig.AllowMissingVerdicts,
		gracefulShutdownDuration: gracefulShutdownDuration,
	}

	srv.txFilter = NewTxFilter(srv.convertSendReqToSendTx, srv.txFilterModules()...)

	return srv, nil
}

// txFilterModules assembles the ordered submission-filter pipeline:
// ChainID → SenderRateLimit → Interop → TxMiddleware. The order is fixed here
// and is the single source of truth for module sequencing.
func (s *Server) txFilterModules() []TxFilterModule {
	var modules []TxFilterModule
	if len(s.allowedChainIds) > 0 { // chain-ID enforcement is independent of either rate limiter
		modules = append(modules, &chainIDModule{allowedChainIds: s.allowedChainIds})
	}
	if s.senderLim != nil {
		modules = append(modules, &senderRateLimitModule{lim: s.senderLim})
	}
	modules = append(modules, &interopModule{ // interopStrategy is always non-nil
		strategy:         s.interopStrategy,
		interopSenderLim: s.interopSenderLim,
		validatingCfg:    s.interopValidatingConfig,
	})
	if s.enableTxValidation {
		modules = append(modules, &txMiddlewareModule{
			endpoint:             s.txValidationEndpoint,
			fn:                   s.txValidationFn,
			failOpen:             s.txValidationFailOpen,
			allowMissingVerdicts: s.txValidationAllowMissing,
			methods:              s.txValidationMethods,
		})
	}
	return modules
}

func (s *Server) RPCListenAndServe(host string, port int) error {
	s.srvMu.Lock()
	hdlr := mux.NewRouter()
	hdlr.HandleFunc("/healthz", s.HandleHealthz).Methods("GET")
	hdlr.HandleFunc("/", s.HandleRPC).Methods("POST")
	hdlr.HandleFunc("/{authorization}", s.HandleRPC).Methods("POST")
	c := cors.New(cors.Options{
		AllowedOrigins: []string{"*"},
	})
	addr := fmt.Sprintf("%s:%d", host, port)
	s.rpcServer = &http.Server{
		Handler: instrumentedHdlr(c.Handler(hdlr)),
		Addr:    addr,
	}
	log.Info("starting HTTP server", "addr", addr)
	s.srvMu.Unlock()
	return s.rpcServer.ListenAndServe()
}

func (s *Server) WSListenAndServe(host string, port int) error {
	s.srvMu.Lock()
	hdlr := mux.NewRouter()
	hdlr.HandleFunc("/", s.HandleWS)
	hdlr.HandleFunc("/{authorization}", s.HandleWS)
	c := cors.New(cors.Options{
		AllowedOrigins: []string{"*"},
	})
	addr := fmt.Sprintf("%s:%d", host, port)
	s.wsServer = &http.Server{
		Handler: instrumentedHdlr(c.Handler(hdlr)),
		Addr:    addr,
	}
	log.Info("starting WS server", "addr", addr)
	s.srvMu.Unlock()
	return s.wsServer.ListenAndServe()
}

func (s *Server) Drain() {
	s.isDraining.Store(true)
	time.Sleep(s.gracefulShutdownDuration)
}

func (s *Server) Shutdown() {
	s.srvMu.Lock()
	defer s.srvMu.Unlock()
	if s.rpcServer != nil {
		_ = s.rpcServer.Shutdown(context.Background())
	}
	if s.wsServer != nil {
		_ = s.wsServer.Shutdown(context.Background())
	}
	for _, bg := range s.BackendGroups {
		bg.Shutdown()
	}
	if s.rateLimitTracker != nil {
		s.rateLimitTracker.Stop()
	}
}

func (s *Server) HandleHealthz(w http.ResponseWriter, r *http.Request) {
	if s.isDraining.Load() {
		http.Error(w, "Server is draining", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("OK"))
}

func (s *Server) HandleRPC(w http.ResponseWriter, r *http.Request) {
	// Time the whole HTTP JSON-RPC request, including body read and response
	// write. methodLabel starts unknown and is replaced once the method, or the
	// fact that this is a batch, is known. GET /healthz and WebSocket
	// connections are not handled here.
	start := time.Now()
	methodLabel := MethodUnknown
	defer func() {
		RecordHTTPRequestByMethodDuration(methodLabel, time.Since(start))
	}()

	var ctx context.Context
	clientIP := s.clientIP(r)
	if s.requestLogSampleRate > 0 && mrand.Float64() < s.requestLogSampleRate {
		sw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		w = sw
		defer func() {
			// ctx is nil when populateContext rejected the request.
			reqID, auth := "", ""
			if ctx != nil {
				reqID, auth = GetReqID(ctx), GetAuthCtx(ctx)
			}
			log.Info("served RPC request",
				"req_id", reqID,
				"auth", auth,
				"remote_ip", clientIP,
				"method", methodLabel,
				"status", sw.status,
				"duration_ms", time.Since(start).Milliseconds(),
			)
		}()
	}

	ctx = s.populateContext(w, r, clientIP)
	if ctx == nil {
		return
	}

	// Reject new requests during drain
	if s.isDraining.Load() {
		httpResponseCodesTotal.WithLabelValues(strconv.Itoa(http.StatusServiceUnavailable)).Inc()
		http.Error(w, "Server is draining", http.StatusServiceUnavailable)
		return
	}

	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, s.timeout)
	defer cancel()

	// User can provide an API key via the "X-Api-Key" header
	apiKey := r.Header.Get("X-Api-Key")
	bypassLimit := s.isValidAPIKey(apiKey)

	isLimited, err := s.limiterForRequest(ctx, r, bypassLimit)
	if err != nil {
		writeRPCError(ctx, w, nil, err)
		return
	}

	log.Debug(
		"received RPC request",
		"req_id", GetReqID(ctx),
		"auth", GetAuthCtx(ctx),
		"user_agent", r.Header.Get("User-Agent"),
		"origin", r.Header.Get("Origin"),
		"remote_ip", GetClientIP(ctx),
	)

	body, err := io.ReadAll(LimitReader(r.Body, s.maxBodySize))
	if errors.Is(err, ErrLimitReaderOverLimit) {
		log.Error("request body too large", "req_id", GetReqID(ctx))
		RecordRPCError(ctx, BackendProxyd, MethodUnknown, ErrRequestBodyTooLarge)
		writeRPCError(ctx, w, nil, ErrRequestBodyTooLarge)
		return
	}
	if err != nil {
		log.Error("error reading request body", "err", err)
		writeRPCError(ctx, w, nil, ErrInternal)
		return
	}
	RecordRequestPayloadSize(ctx, len(body))

	if s.enableRequestLog {
		log.Info("Raw RPC request",
			"body", truncate(string(body), s.maxRequestBodyLogLen),
			"req_id", GetReqID(ctx),
			"auth", GetAuthCtx(ctx),
		)
	}

	if IsBatch(body) {
		// A batch has no single method. Parse failures stay on this label: the
		// body was a batch envelope even when its elements could not be read.
		// handleBatchRPC may override it for the proxyd_healthz short-circuit.
		methodLabel = MethodBatch
		reqs, err := ParseBatchRPCReq(body)
		if err != nil {
			log.Error("error parsing batch RPC request", "err", err)
			RecordRPCError(ctx, BackendProxyd, MethodUnknown, err)
			writeRPCError(ctx, w, nil, ErrParseErr)
			return
		}

		RecordBatchSize(len(reqs))

		if len(reqs) > s.maxBatchSize {
			RecordRPCError(ctx, BackendProxyd, MethodUnknown, ErrTooManyBatchRequests)
			writeRPCError(ctx, w, nil, ErrTooManyBatchRequests)
			return
		}

		if len(reqs) == 0 {
			writeRPCError(ctx, w, nil, ErrInvalidRequest("must specify at least one batch call"))
			return
		}

		batchRes, batchContainsCached, servedBy, label, err := s.handleBatchRPC(ctx, reqs, isLimited, true, bypassLimit)
		methodLabel = label
		if err == context.DeadlineExceeded {
			writeRPCError(ctx, w, nil, ErrGatewayTimeout)
			return
		}
		if errors.Is(err, ErrConsensusGetReceiptsCantBeBatched) ||
			errors.Is(err, ErrConsensusGetReceiptsInvalidTarget) {
			writeRPCError(ctx, w, nil, ErrInvalidRequest(err.Error()))
			return
		}
		if err != nil {
			writeRPCError(ctx, w, nil, ErrInternal)
			return
		}
		if s.enableServedByHeader {
			w.Header().Set("x-served-by", servedBy)
		}
		setCacheHeader(w, batchContainsCached)
		writeBatchRPCRes(ctx, w, batchRes)
		return
	}

	rawBody := json.RawMessage(body)
	backendRes, cached, servedBy, label, err := s.handleBatchRPC(ctx, []json.RawMessage{rawBody}, isLimited, false, bypassLimit)
	methodLabel = label
	if err != nil {
		if errors.Is(err, ErrConsensusGetReceiptsCantBeBatched) ||
			errors.Is(err, ErrConsensusGetReceiptsInvalidTarget) {
			writeRPCError(ctx, w, nil, ErrInvalidRequest(err.Error()))
			return
		}
		writeRPCError(ctx, w, nil, ErrInternal)
		return
	}
	if s.enableServedByHeader {
		w.Header().Set("x-served-by", servedBy)
	}
	setCacheHeader(w, cached)
	writeRPCRes(ctx, w, backendRes[0])
}

// reqSizeLimitCheck is a function which helps define, check and limit the size of the incoming request beyond the "max_body_size_bytes" setting.
// Rest, if you would like this kind of check to happen at the inception of the request (before the request is parsed into RPCReq), it's better to use the "max_body_size_bytes"
func reqSizeLimitCheck(ctx context.Context, tx *types.Transaction, maxSize int) error {
	if maxSize <= 0 {
		return nil
	}

	reqBytes, err := tx.MarshalJSON()
	if err != nil {
		log.Error("error marshalling RPC request", "err", err, "req_id", GetReqID(ctx))
		return ErrInternal
	}

	if len(reqBytes) > maxSize {
		log.Error(
			"request exceeds maximum size limit",
			"size", len(reqBytes),
			"max_size", maxSize,
			"req_id", GetReqID(ctx),
		)
		return ErrRequestBodyTooLarge
	}

	return nil
}

func checkInteropAndReturnAccessList(ctx context.Context, tx *types.Transaction) ([]common.Hash, bool, error) {
	interopAccessList := txToInteropAccessList(tx)
	if len(interopAccessList) == 0 {
		log.Debug(
			"no interop access list found, inferring the absence of executing messages and skipping interop validation",
			"source", "rpc",
			"req_id", GetReqID(ctx),
		)
		return nil, false, nil
	}

	return interopAccessList, true, nil
}

// txToInteropAccessList returns the raw CrossL2Inbox storage keys of tx's access list, in order.
// The strategies parse and validate them.
func txToInteropAccessList(tx *types.Transaction) []common.Hash {
	var entries []common.Hash
	for _, tuple := range tx.AccessList() {
		if tuple.Address == predeploys.CrossL2InboxAddr {
			entries = append(entries, tuple.StorageKeys...)
		}
	}
	return entries
}

// interopValidationResult classifies the outcome of an interop access list
// validation for metrics purposes. It keys on the same helpers the validation
// strategies use, rather than the raw HTTP status, so the buckets match how the
// filter actually treats each error:
//   - "passed":   the transaction was validated successfully (err == nil).
//   - "failsafe": the filter rejected the tx because failsafe mode is engaged — a
//     deliberate reject-all (see isFailsafeError), not a per-tx verdict.
//   - "filtered": a definitive INVALID verdict from the filter (see
//     isDefinitiveInteropRejection).
//   - "errored":  validation could not be completed reliably — soft out-of-sync
//     failures (ErrFuture/ErrUninitialized, see isSoftInteropFailure), 5xx/transport
//     failures, no interop filter backend, or an internal error.
//
// Note: soft out-of-sync failures are 4xx but are not rejections (the node just
// lacks the data yet), so they intentionally land in "errored", not "filtered".
func interopValidationResult(err error) string {
	if err == nil {
		return "passed"
	}
	if isFailsafeError(err) {
		return "failsafe"
	}
	if isDefinitiveInteropRejection(err) {
		return "filtered"
	}
	return "errored"
}

// interopValidationReason returns a low-cardinality label for the interop
// validation outcome, for metrics breakdown. It reuses the interop RPC error
// code that ParseInteropError already resolved rather than introducing a
// separate mapping:
//   - "none":     validation passed (err == nil).
//   - the interop RPC error code as a string (e.g. "-320500"), when rejected.
//   - "internal": a non-RPCErr error (e.g. backend unavailable, internal error).
//
// Note: failsafe has a dedicated code (-320602) as of optimism#21205, so it is
// already distinguishable from generic invalid-params (-32602); any remaining
// overloaded codes are not further disambiguated here. A symbolic breakdown can
// be layered on later.
func interopValidationReason(err error) string {
	if err == nil {
		return "none"
	}
	var rpcErr *RPCErr
	if errors.As(err, &rpcErr) {
		return strconv.Itoa(rpcErr.Code)
	}
	return "internal"
}

func (s *Server) prepareRPCForForward(
	ctx context.Context,
	parsedReq *RPCReq,
	isLimited limiterFunc,
	bypassLimit bool,
	source string,
	tr *tapReqElem,
) (*RPCRes, string, *common.Hash) {
	if err := ValidateRPCReq(parsedReq); err != nil {
		RecordRPCError(ctx, BackendProxyd, MethodUnknown, err)
		tr.reject(tapRejectInvalid)
		return NewRPCErrorRes(nil, err), "", nil
	}

	if parsedReq.Method == "eth_accounts" {
		RecordRPCForward(ctx, BackendProxyd, "eth_accounts", source)
		return NewRPCRes(parsedReq.ID, emptyArrayResponse), "", nil
	}

	group := s.rpcMethodMappings[parsedReq.Method]
	if group == "" {
		// Use constant method_not_allowed to prevent DOS vector that fills up memory
		// with arbitrary method names.
		log.Info(
			"blocked request for non-whitelisted method",
			"source", source,
			"req_id", GetReqID(ctx),
			"method", parsedReq.Method,
			"remote_ip", GetClientIP(ctx),
		)
		RecordRPCError(ctx, BackendProxyd, MethodNotAllowed, ErrMethodNotWhitelisted)
		tr.reject(tapRejectNotAllowed)
		return NewRPCErrorRes(parsedReq.ID, ErrMethodNotWhitelisted), "", nil
	}

	if isLimited(parsedReq.Method) {
		log.Debug(
			"rate limited RPC",
			"source", source,
			"req_id", GetReqID(ctx),
			"method", parsedReq.Method,
			"auth", GetAuthCtx(ctx),
			"remote_ip", GetClientIP(ctx),
		)
		RecordRPCError(ctx, BackendProxyd, parsedReq.Method, ErrOverRateLimit)
		tr.reject(tapRejectRateLimit)
		return NewRPCErrorRes(parsedReq.ID, ErrOverRateLimit), "", nil
	}

	var txHash *common.Hash
	if s.txFilter.IsSubmissionMethod(parsedReq.Method) {
		sub, err := s.txFilter.Build(ctx, parsedReq, bypassLimit)
		if err != nil {
			RecordRPCError(ctx, BackendProxyd, parsedReq.Method, err)
			tr.reject(tapRejectDecode)
			return NewRPCErrorRes(parsedReq.ID, err), "", nil
		}

		// Preserve the single-tx forwarding log; bundles are not sendRawTransaction.
		if sub.Method == "eth_sendRawTransaction" || sub.Method == "eth_sendRawTransactionConditional" {
			hash := sub.Txs[0].Hash()
			txHash = &hash
		}

		if module, err := s.txFilter.apply(ctx, sub); err != nil {
			RecordRPCError(ctx, BackendProxyd, parsedReq.Method, err)
			tr.reject(module)
			return NewRPCErrorRes(parsedReq.ID, err), "", nil
		}
	}

	return nil, group, txHash
}

// metricMethodName bounds the method_name label cardinality. Method names are
// client-supplied and reachable by unauthenticated clients, so anything outside
// the configured whitelist collapses to MethodNotAllowed rather than becoming an
// unbounded Prometheus label value.
func (s *Server) metricMethodName(method string) string {
	if method == "" {
		return MethodUnknown
	}
	if method == "eth_accounts" {
		// eth_accounts is answered locally by prepareRPCForForward, before the
		// rpcMethodMappings lookup (proxyd never forwards it to a backend), so it
		// is deliberately absent from rpc_method_mappings. Without this
		// passthrough it would collapse to MethodNotAllowed and pollute that
		// bucket — the one operators grep to find clients calling unsupported
		// methods — with 200s.
		return method
	}
	if s.rpcMethodMappings[method] == "" {
		return MethodNotAllowed
	}
	return method
}

// httpRequestMethodLabel is the method_name for one HTTP JSON-RPC request.
// Batches collapse to MethodBatch. A single call uses the already-bounded
// callMethods entry. The proxyd_healthz short-circuit returns before
// callMethods is filled, so that path reports proxydHealthzMethod itself.
func httpRequestMethodLabel(isBatch bool, callMethods []string) string {
	if isBatch {
		return MethodBatch
	}
	if len(callMethods) == 0 || callMethods[0] == "" {
		return MethodUnknown
	}
	return callMethods[0]
}

func (s *Server) handleBatchRPC(ctx context.Context, reqs []json.RawMessage, isLimited limiterFunc, isBatch bool, bypassLimit bool) ([]*RPCRes, bool, string, string, error) {
	// A request set is transformed into groups of batches.
	// Each batch group maps to a forwarded JSON-RPC batch request (subject to maxUpstreamBatchSize constraints)
	// A groupID is used to decouple Requests that have duplicate ID so they're not part of the same batch that's
	// forwarded to the backend. This is done to ensure that the order of JSON-RPC Responses match the Request order
	// as the backend MAY return Responses out of order.
	// NOTE: Duplicate request ids induces 1-sized JSON-RPC batches
	type batchGroup struct {
		groupID      int
		backendGroup string
	}

	responses := make([]*RPCRes, len(reqs))
	// Per-element attribution for proxyd_rpc_calls_total, parallel to responses.
	callMethods := make([]string, len(reqs))
	callBackends := make([]string, len(reqs))
	batches := make(map[batchGroup][]batchElem)
	ids := make(map[string]int, len(reqs))
	txHashes := make(map[int]common.Hash) // tracks tx hashes by request index for forwarding logs

	// Traffic tap: request-record state, created on the first element whose
	// method the tap records; nil otherwise.
	var tr *tapRequests

	for i := range reqs {
		parsedReq, err := ParseRPCReq(reqs[i])
		if err != nil {
			log.Info("error parsing RPC call", "source", "rpc", "err", err)
			responses[i] = NewRPCErrorRes(nil, err)
			callMethods[i] = MethodUnknown
			callBackends[i] = BackendProxyd
			if s.tap.wantsRequest("") { // only with request_methods = ["*"]
				te := s.tap.requestElem(&tr, ctx, len(reqs), isBatch, i, "", nil)
				te.servedBy, te.done = BackendProxyd, time.Now()
			}
			continue
		}

		// Simple health check
		if len(reqs) == 1 && parsedReq.Method == proxydHealthzMethod {
			// Deliberately not recorded in proxyd_rpc_calls_total: this is a probe,
			// not client RPC traffic, and would dilute the SLO denominator.
			res := &RPCRes{
				ID:      parsedReq.ID,
				JSONRPC: JSONRPCVersion,
				Result:  "OK",
			}
			return []*RPCRes{res}, false, "", proxydHealthzMethod, nil
		}

		callMethods[i] = s.metricMethodName(parsedReq.Method)

		var te *tapReqElem
		if s.tap.wantsRequest(parsedReq.Method) {
			te = s.tap.requestElem(&tr, ctx, len(reqs), isBatch, i, parsedReq.Method, parsedReq.Params)
		}
		localRes, group, txHash := s.prepareRPCForForward(ctx, parsedReq, isLimited, bypassLimit, RPCRequestSourceHTTP, te)
		if localRes != nil {
			responses[i] = localRes
			callBackends[i] = BackendProxyd
			if te != nil {
				te.servedBy, te.done = BackendProxyd, time.Now()
			}
			continue
		}
		if txHash != nil {
			txHashes[i] = *txHash
		}

		id := string(parsedReq.ID)
		// If this is a duplicate Request ID, move the Request to a new batchGroup
		ids[id]++
		batchGroupID := ids[id]
		batchGroup := batchGroup{groupID: batchGroupID, backendGroup: group}
		batches[batchGroup] = append(batches[batchGroup], batchElem{parsedReq, i})
	}

	servedBy := make(map[string]bool, 0)
	var cached bool
	for group, batch := range batches {
		var cacheMisses []batchElem

		for _, req := range batch {
			backendRes, _ := s.cache.GetRPC(ctx, req.Req)
			if backendRes != nil {
				responses[req.Index] = backendRes
				callBackends[req.Index] = BackendCache
				cached = true
				if tr != nil {
					tr.answered(req.Index, BackendCache, time.Now())
				}
			} else {
				cacheMisses = append(cacheMisses, req)
			}
		}

		// Create minibatches - each minibatch must be no larger than the maxUpstreamBatchSize
		numBatches := int(math.Ceil(float64(len(cacheMisses)) / float64(s.maxUpstreamBatchSize)))
		for i := 0; i < numBatches; i++ {
			if ctx.Err() == context.DeadlineExceeded {
				log.Info("short-circuiting batch RPC",
					"req_id", GetReqID(ctx),
					"auth", GetAuthCtx(ctx),
					"batch_index", i,
				)
				batchRPCShortCircuitsTotal.Inc()
				// The whole request set failed wholesale: this function returns a bare
				// error, so HandleRPC writes a single error envelope for the entire
				// request set. The client receives none of the per-element results
				// computed so far (cache hits, locally-answered elements, or minibatches
				// already forwarded in a prior iteration) — every element must be
				// recorded with the status the client actually received, not the
				// per-element status that never reached it.
				//
				// That status differs between the batch and single-request paths — see
				// deadlineShortCircuitStatus.
				recordRPCCallsAll(callMethods, callBackends, RPCRequestSourceHTTP, deadlineShortCircuitStatus(isBatch))
				if tr != nil {
					// The error HandleRPC writes for DeadlineExceeded.
					wholesale := ErrInternal
					if isBatch {
						wholesale = ErrGatewayTimeout
					}
					s.tap.emitRequests(tr, nil, wholesale)
				}
				return nil, false, "", httpRequestMethodLabel(isBatch, callMethods), context.DeadlineExceeded
			}

			start := i * s.maxUpstreamBatchSize
			end := int(math.Min(float64(start+s.maxUpstreamBatchSize), float64(len(cacheMisses))))
			elems := cacheMisses[start:end]
			if tr != nil {
				for _, elem := range elems {
					tr.elems[elem.Index].forwarded = true
				}
			}
			forwardStart := time.Now()
			res, sb, err := s.BackendGroups[group.backendGroup].Forward(ctx, createBatchRequest(elems), isBatch)
			forwardDuration := time.Since(forwardStart)
			servedBy[sb] = true

			if err != nil {
				if errors.Is(err, ErrConsensusGetReceiptsCantBeBatched) ||
					errors.Is(err, ErrConsensusGetReceiptsInvalidTarget) {
					// HandleRPC writes ErrInvalidRequest (400) for these errors, as a
					// single envelope for the whole request set — see the short-circuit
					// case above for why every element must use the fallback status
					// rather than any per-element result computed so far.
					recordRPCCallsAll(callMethods, callBackends, RPCRequestSourceHTTP, statusCodeBadRequest)
					if tr != nil {
						s.tap.emitRequests(tr, nil, ErrInvalidRequest(err.Error()))
					}
					return nil, false, "", httpRequestMethodLabel(isBatch, callMethods), err
				}
				log.Error(
					"error forwarding RPC batch",
					"batch_size", len(elems),
					"backend_group", group.backendGroup,
					"req_id", GetReqID(ctx),
					"err", err,
				)
				res = nil
				for _, elem := range elems {
					res = append(res, NewRPCErrorRes(elem.Req.ID, err))
				}
			}

			// Log forwarding for sendRawTransaction requests (success path only)
			if err == nil && s.enableTxHashLogging {
				for _, elem := range elems {
					if txHash, ok := txHashes[elem.Index]; ok {
						log.Info("sendRawTransaction forwarded",
							"tx_hash", txHash,
							"req_id", GetReqID(ctx),
							"backend", sb,
							"backend_group", group.backendGroup,
							"duration_ms", forwardDuration.Milliseconds(),
						)
					}
				}
			}

			// Feed the tx-UX monitor. Non-blocking by construction (Observe is a
			// select/default channel send); per-element RPC errors are skipped —
			// a tx the backend rejected will never land and would only count as
			// a false timeout.
			if err == nil && s.txMonitor != nil {
				receivedAt := GetReqReceivedAt(ctx)
				for i, elem := range elems {
					if txHash, ok := txHashes[elem.Index]; ok && i < len(res) && res[i] != nil && !res[i].IsError() {
						s.txMonitor.Observe(txHash, group.backendGroup, RPCRequestSourceHTTP, receivedAt)
					}
				}
			}

			// sb is "" when the forward failed outright, and also when consensus or
			// block-tag rewriting overrode every element so no backend was contacted at
			// all (BackendGroup.ForwardWithSource). backendNameFromServedBy resolves
			// both to BackendProxyd, which is the correct attribution: neither case was
			// served by a backend.
			forwardedBy := backendNameFromServedBy(sb)
			var tapDone time.Time
			if tr != nil {
				tapDone = time.Now()
			}
			for i := range elems {
				responses[elems[i].Index] = res[i]
				if tr != nil {
					tapServedBy := sb
					if res[i].servedLocally || sb == "" {
						tapServedBy = BackendProxyd
					}
					tr.answered(elems[i].Index, tapServedBy, tapDone)
				}
				// With a *partial* override, sb names the backend that served the
				// remaining elements, so the overridden ones must not inherit it — they
				// were answered by proxyd from consensus state or rejected by a rewrite.
				if res[i].servedLocally {
					callBackends[elems[i].Index] = BackendProxyd
				} else {
					callBackends[elems[i].Index] = forwardedBy
				}

				// TODO(inphi): batch put these
				if res[i].Error == nil && res[i].Result != nil {
					if err := s.cache.PutRPC(ctx, elems[i].Req, res[i]); err != nil {
						log.Warn(
							"cache put error",
							"req_id", GetReqID(ctx),
							"err", err,
						)
					}
				}
			}
		}
	}

	servedByString := ""
	for sb := range servedBy {
		if servedByString != "" {
			servedByString += ", "
		}
		servedByString += sb
	}

	recordRPCCalls(responses, callMethods, callBackends, RPCRequestSourceHTTP, statusCodeInternal)

	if tr != nil {
		s.tap.emitRequests(tr, responses, nil)
	}

	return responses, cached, servedByString, httpRequestMethodLabel(isBatch, callMethods), nil
}

func (s *Server) HandleWS(w http.ResponseWriter, r *http.Request) {
	ctx := s.populateContext(w, r, s.clientIP(r))
	if ctx == nil {
		return
	}

	// Reject new WebSocket connections during drain
	if s.isDraining.Load() {
		// httpResponseCodesTotal is deliberately NOT incremented here (unlike the
		// HTTP drain rejection above): WS responses never flow through
		// writeRPCRes/writeBatchRPCRes, so no successful WS response is in this
		// metric's population. Counting only the WS drain rejection would add a
		// numerator entry with no denominator baseline.
		http.Error(w, "Server is draining", http.StatusServiceUnavailable)
		return
	}
	ctx = context.WithoutCancel(ctx)

	log.Info("received WS connection", "req_id", GetReqID(ctx), "remote_ip", GetClientIP(ctx))

	// User can provide an API key via the "X-Api-Key" header
	apiKey := r.Header.Get("X-Api-Key")
	bypassLimit := s.isValidAPIKey(apiKey)
	isLimited, err := s.limiterForRequest(ctx, r, bypassLimit)
	if err != nil {
		http.Error(w, "request does not include a remote IP", http.StatusBadRequest)
		return
	}

	clientConn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Error("error upgrading client conn", "auth", GetAuthCtx(ctx), "req_id", GetReqID(ctx), "err", err)
		return
	}
	clientConn.SetReadLimit(s.maxBodySize)

	proxier, err := s.wsBackendGroup.ProxyWS(ctx, clientConn, s.wsMethodWhitelist, s.maxBodySize)
	if err != nil {
		if errors.Is(err, ErrNoBackends) {
			RecordUnserviceableRequest(ctx, RPCRequestSourceWS)
		}
		log.Error("error dialing ws backend", "auth", GetAuthCtx(ctx), "req_id", GetReqID(ctx), "err", err)
		clientConn.Close()
		return
	}

	activeClientWsConnsGauge.WithLabelValues(GetAuthCtx(ctx)).Inc()
	proxier.requestHandler = s.shouldHandleWSRPC
	proxier.requestProcessor = func(ctx context.Context, req *RPCReq) *RPCRes {
		return s.handleWSRPC(ctx, req, isLimited, bypassLimit)
	}
	proxier.maxConcurrentRequests = s.maxConcurrentWSRPCs
	go func() {
		// Below call blocks so run it in a goroutine.
		if err := proxier.Proxy(ctx); err != nil {
			log.Error("error proxying websocket", "auth", GetAuthCtx(ctx), "req_id", GetReqID(ctx), "err", err)
		}
		activeClientWsConnsGauge.WithLabelValues(GetAuthCtx(ctx)).Dec()
	}()

	log.Info("accepted WS connection", "auth", GetAuthCtx(ctx), "req_id", GetReqID(ctx))
}

func (s *Server) shouldHandleWSRPC(req *RPCReq) bool {
	if s.rpcMethodMappings[req.Method] != "" {
		return true
	}
	if s.txFilter != nil && s.txFilter.IsSubmissionMethod(req.Method) {
		return true
	}
	return s.enableTxValidation && s.txValidationMethods.Contains(req.Method)
}

func (s *Server) handleWSRPC(ctx context.Context, req *RPCReq, isLimited limiterFunc, bypassLimit bool) *RPCRes {
	// Traffic tap: begin the request record before handling, which may
	// rewrite req.Method and req.Params.
	var tapEv *tapEvent
	var te *tapReqElem
	if s.tap.wantsRequest(req.Method) {
		tapEv = s.tap.beginWSRequest(ctx, req)
		te = &tapEv.r
	}
	res, servedBy := s.handleWSRPCInner(ctx, req, isLimited, bypassLimit, te)
	RecordRPCCall(
		backendNameFromServedBy(servedBy),
		s.metricMethodName(req.Method),
		statusCodeForRPCRes(res),
		RPCRequestSourceWS,
	)
	if tapEv != nil {
		s.tap.endWSRequest(tapEv, res, servedBy)
	}
	return res
}

// handleWSRPCInner resolves a single WS RPC and reports which backend served it.
// The empty string means no backend was reached — proxyd answered locally.
func (s *Server) handleWSRPCInner(ctx context.Context, req *RPCReq, isLimited limiterFunc, bypassLimit bool, tr *tapReqElem) (*RPCRes, string) {
	if s.rpcMethodMappings[req.Method] == "" {
		RecordRPCError(ctx, BackendProxyd, MethodNotAllowed, ErrMethodNotWhitelisted)
		tr.reject(tapRejectNotAllowed)
		return NewRPCErrorRes(req.ID, ErrMethodNotWhitelisted), ""
	}

	localRes, group, txHash := s.prepareRPCForForward(ctx, req, isLimited, bypassLimit, RPCRequestSourceWS, tr)
	if localRes != nil {
		return localRes, ""
	}
	if tr != nil {
		tr.forwarded = true
	}

	forwardStart := time.Now()
	res, servedBy, err := s.BackendGroups[group].ForwardWithSource(ctx, []*RPCReq{req}, false, RPCRequestSourceWS)
	forwardDuration := time.Since(forwardStart)
	if err != nil {
		log.Error(
			"error forwarding WS RPC",
			"backend_group", group,
			"req_id", GetReqID(ctx),
			"err", err,
		)
		return NewRPCErrorRes(req.ID, err), servedBy
	}
	if len(res) == 0 {
		log.Error(
			"empty response forwarding WS RPC",
			"backend_group", group,
			"req_id", GetReqID(ctx),
		)
		return NewRPCErrorRes(req.ID, ErrInternal), servedBy
	}

	if txHash != nil && s.enableTxHashLogging {
		log.Info("sendRawTransaction forwarded",
			"tx_hash", *txHash,
			"req_id", GetReqID(ctx),
			"backend", servedBy,
			"backend_group", group,
			"duration_ms", forwardDuration.Milliseconds(),
			"source", RPCRequestSourceWS,
		)
	}

	if txHash != nil && s.txMonitor != nil && res[0] != nil && !res[0].IsError() {
		s.txMonitor.Observe(*txHash, group, RPCRequestSourceWS, GetReqReceivedAt(ctx))
	}

	return res[0], servedBy
}

// populateContext takes the already resolved client IP so that a fallback is
// counted once per request.
func (s *Server) populateContext(w http.ResponseWriter, r *http.Request, clientIP string) context.Context {
	vars := mux.Vars(r)
	authorization := vars["authorization"]
	xff := s.forwardedChain(r)
	if xff == "" {
		xff = hostFromRemoteAddr(r.RemoteAddr)
	}

	ctx := context.WithValue(r.Context(), ContextKeyXForwardedFor, xff) // nolint:staticcheck
	ctx = context.WithValue(ctx, ContextKeyClientIP, clientIP)          // nolint:staticcheck
	ctx = context.WithValue(ctx, ContextKeyReqReceivedAt, time.Now())   // nolint:staticcheck

	opTxProxyAuth := r.Header.Get(DefaultOpTxProxyAuthHeader)
	if opTxProxyAuth != "" {
		ctx = context.WithValue(ctx, ContextKeyOpTxProxyAuth, opTxProxyAuth) // nolint:staticcheck
	}

	if len(s.authenticatedPaths) > 0 {
		if authorization == "" {
			// No API key provided - allow if public access is enabled
			if s.publicAccess {
				log.Debug("allowing unauthenticated request due to public_access enabled")
			} else {
				log.Info("blocked unauthorized request", "authorization", authorization)
				httpResponseCodesTotal.WithLabelValues("401").Inc()
				w.WriteHeader(401)
				return nil
			}
		} else if s.authenticatedPaths[authorization] == "" {
			// Invalid API key provided - always reject regardless of public_access
			httpResponseCodesTotal.WithLabelValues("401").Inc()
			w.WriteHeader(401)
			return nil
		} else {
			// Valid authentication provided
			ctx = context.WithValue(ctx, ContextKeyAuth, s.authenticatedPaths[authorization]) // nolint:staticcheck
		}
	}

	return context.WithValue(
		ctx,
		ContextKeyReqID, // nolint:staticcheck
		randStr(10),
	)
}

// forwardedChain returns the IP header as forwarded to backends. With trusted
// hops it joins every non-empty field in order, since proxies may append to
// any field and the backend should see the chain proxyd resolved against.
func (s *Server) forwardedChain(r *http.Request) string {
	if s.xffTrustedHops == nil {
		return r.Header.Get(s.rateLimitHeader)
	}
	var fields []string
	for _, v := range r.Header.Values(s.rateLimitHeader) {
		if v = strings.TrimSpace(v); v != "" {
			fields = append(fields, v)
		}
	}
	return strings.Join(fields, ", ")
}

// clientIP returns the caller's IP: the IP header entry immediately left of the
// xffTrustedHops entries appended by trusted proxies, or the peer address when
// the header is absent or too short to have passed through them. With
// xffTrustedHops set, every fallback is counted and logged.
func (s *Server) clientIP(r *http.Request) string {
	if s.xffTrustedHops == nil {
		header := r.Header.Get(s.rateLimitHeader)
		if header == "" {
			return hostFromRemoteAddr(r.RemoteAddr)
		}
		return stripXFF(header)
	}
	hops := *s.xffTrustedHops
	header := s.forwardedChain(r)
	if header == "" {
		// A trusted proxy always sets the header, so its absence is a fallback.
		return s.clientIPFallback(r, header, "header_too_short")
	}
	entries := strings.Split(header, ",")
	if len(entries) <= hops {
		return s.clientIPFallback(r, header, "header_too_short")
	}
	ip := strings.TrimSpace(entries[len(entries)-1-hops])
	if net.ParseIP(ip) == nil {
		return s.clientIPFallback(r, header, "invalid_entry")
	}
	return ip
}

func (s *Server) clientIPFallback(r *http.Request, header, reason string) string {
	clientIPFallbacksTotal.WithLabelValues(reason).Inc()
	log.Debug("client IP fell back to peer address",
		"reason", reason,
		"xff", truncate(header, 256),
		"peer", r.RemoteAddr,
		"xff_trusted_hops", *s.xffTrustedHops,
	)
	return hostFromRemoteAddr(r.RemoteAddr)
}

func hostFromRemoteAddr(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil {
		return host
	}
	if net.ParseIP(remoteAddr) != nil {
		return remoteAddr
	}
	return ""
}

func randStr(l int) string {
	b := make([]byte, l)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (s *Server) isUnlimitedOrigin(origin string) bool {
	for _, pat := range s.limExemptOrigins {
		if pat.MatchString(origin) {
			return true
		}
	}

	return false
}

func (s *Server) isUnlimitedUserAgent(origin string) bool {
	for _, pat := range s.limExemptUserAgents {
		if pat.MatchString(origin) {
			return true
		}
	}
	return false
}

func (s *Server) isValidAPIKey(key string) bool {
	for _, v := range s.limExemptKeys {
		if subtle.ConstantTimeCompare([]byte(key), []byte(v)) == 1 {
			return true
		}
	}
	return false
}

func (s *Server) limiterForRequest(ctx context.Context, r *http.Request, bypassLimit bool) (limiterFunc, error) {
	origin := r.Header.Get("Origin")
	userAgent := r.Header.Get("User-Agent")
	key := GetClientIP(ctx)
	lims := limiterSet{base: s.mainLim, methods: s.overrideLims}
	trackingKey := "ip:" + key
	if alias, authenticated := ctx.Value(ContextKeyAuth).(string); authenticated && s.authLims != nil {
		key = alias
		lims = *s.authLims
		if aliasLims, ok := s.aliasLims[alias]; ok {
			lims = *aliasLims
		}
		trackingKey = "auth_alias:" + alias
	} else if key == "" {
		return nil, ErrInvalidRequest("request does not include a remote IP")
	}
	isUnlimitedOrigin := s.isUnlimitedOrigin(origin)
	isUnlimitedUserAgent := s.isUnlimitedUserAgent(userAgent)

	isLimited := func(method string) bool {
		if bypassLimit {
			return false
		}

		lim, isMethodLim := lims.methods[method]
		if !isMethodLim {
			lim = lims.base
		}

		isGloballyLimitedMethod := isMethodLim && s.isGlobalLimit(method)
		if !isGloballyLimitedMethod && (isUnlimitedOrigin || isUnlimitedUserAgent) {
			return false
		}

		if lim == nil {
			return false
		}

		ok, err := lim.Take(ctx, key)
		if err != nil {
			log.Warn("error taking rate limit", "err", err)
			s.trackRateLimited(trackingKey)
			return true
		}
		if !ok {
			s.trackRateLimited(trackingKey)
		}
		return !ok
	}

	return isLimited, nil
}

func (s *Server) trackRateLimited(key string) {
	if s.rateLimitTracker != nil {
		s.rateLimitTracker.recordLimited(key)
	}
}

func (s *Server) isGlobalLimit(method string) bool {
	return s.globallyLimitedMethods[method]
}

// limiterSet checks a call against its method's limiter if one exists, otherwise against base.
type limiterSet struct {
	base    FrontendRateLimiter
	methods map[string]FrontendRateLimiter
}

func newAliasLimiters(cfg RateLimitConfig, defaults *limiterSet, aliases map[string]bool, limiterFactory limiterFactoryFunc) (map[string]*limiterSet, error) {
	if len(cfg.AliasOverrides) == 0 {
		return nil, nil
	}
	if !cfg.UseAuthAlias {
		return nil, errors.New("rate_limit.alias_overrides requires rate_limit.use_auth_alias = true")
	}

	aliasLims := make(map[string]*limiterSet, len(cfg.AliasOverrides))
	for _, alias := range slices.Sorted(maps.Keys(cfg.AliasOverrides)) {
		override := cfg.AliasOverrides[alias]
		if !aliases[alias] {
			return nil, fmt.Errorf("rate_limit.alias_overrides.%s: alias is not defined in [authentication]", alias)
		}
		if err := validateAliasOverride(override); err != nil {
			return nil, fmt.Errorf("rate_limit.alias_overrides.%s: %w", alias, err)
		}

		lims := &limiterSet{base: defaults.base, methods: make(map[string]FrontendRateLimiter)}
		if override.InfiniteRateLimit {
			lims.base = NoopFrontendRateLimiter
		} else if override.BaseRate != nil {
			lims.base = limiterFactory(time.Duration(*override.BaseInterval), *override.BaseRate, "auth_alias:main")
		} else {
			// Limiter instances are shared with the default alias set because every key includes the alias.
			maps.Copy(lims.methods, defaults.methods)
		}
		for method, methodOverride := range override.MethodOverrides {
			if methodOverride.InfiniteRateLimit {
				lims.methods[method] = NoopFrontendRateLimiter
			} else {
				lims.methods[method] = limiterFactory(time.Duration(*methodOverride.Interval), *methodOverride.Limit, "auth_alias:"+method)
			}
		}
		aliasLims[alias] = lims
	}
	return aliasLims, nil
}

func validateAliasOverride(override *AliasRateLimitConfig) error {
	switch {
	case override.InfiniteRateLimit && (override.BaseRate != nil || override.BaseInterval != nil):
		return errors.New("infinite_rate_limit cannot be combined with base_rate or base_interval")
	case (override.BaseRate == nil) != (override.BaseInterval == nil):
		return errors.New("base_rate and base_interval must be set together")
	case override.BaseRate != nil && *override.BaseRate <= 0:
		return errors.New("base_rate must be greater than 0")
	case override.BaseInterval != nil && time.Duration(*override.BaseInterval) < time.Second:
		// Intervals must be at least 1s because truncateNow buckets windows by whole seconds.
		return errors.New("base_interval must be at least 1s")
	case !override.InfiniteRateLimit && override.BaseRate == nil && len(override.MethodOverrides) == 0:
		return errors.New("must set base_rate and base_interval, infinite_rate_limit, or method_overrides")
	}

	for _, method := range slices.Sorted(maps.Keys(override.MethodOverrides)) {
		methodOverride := override.MethodOverrides[method]
		var err error
		switch {
		case methodOverride.InfiniteRateLimit:
			if methodOverride.Limit != nil || methodOverride.Interval != nil {
				err = errors.New("infinite_rate_limit cannot be combined with limit or interval")
			}
		case methodOverride.Limit == nil || methodOverride.Interval == nil:
			err = errors.New("limit and interval must be set unless infinite_rate_limit = true")
		case *methodOverride.Limit < 0:
			err = errors.New("limit must not be negative")
		case time.Duration(*methodOverride.Interval) < time.Second:
			err = errors.New("interval must be at least 1s")
		}
		if err != nil {
			return fmt.Errorf("method_overrides.%s: %w", method, err)
		}
	}
	return nil
}

// convertSendReqToSendTx converts a sendRawTransaction or sendRawTransactionConditional rpc to a transaction.
func (s *Server) convertSendReqToSendTx(ctx context.Context, req *RPCReq) (*types.Transaction, error) {
	var params []any
	if err := json.Unmarshal(req.Params, &params); err != nil {
		log.Debug("error unmarshalling raw transaction params", "err", err, "req_Id", GetReqID(ctx))
		return nil, ErrParseErr
	}

	if req.Method == "eth_sendRawTransaction" && len(params) != 1 {
		log.Debug("raw transaction request has invalid number of params", "req_id", GetReqID(ctx))
		// The error below is identical to the one Geth responds with.
		return nil, ErrInvalidParams("missing value for required argument 0")
	} else if req.Method == "eth_sendRawTransactionConditional" && len(params) != 2 {
		log.Debug("raw transaction conditional request has invalid number of params", "req_id", GetReqID(ctx))
		// The error below is identical to the one Geth responds with.
		return nil, ErrInvalidParams("missing value for required argument 0 or 1")
	}

	address, ok := params[0].(string)
	if !ok {
		return nil, ErrParseErr
	}

	var data hexutil.Bytes
	if err := data.UnmarshalText([]byte(address)); err != nil {
		log.Debug("error decoding raw tx data", "err", err, "req_id", GetReqID(ctx))
		// Geth returns the raw error from UnmarshalText.
		return nil, ErrInvalidParams(err.Error())
	}

	// Inflates a types.Transaction object from the transaction's raw bytes.
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(data); err != nil {
		log.Debug("could not unmarshal transaction", "err", err, "req_id", GetReqID(ctx))
		return nil, ErrInvalidParams(err.Error())
	}

	// Log transaction hash for all sendRawTransaction requests if enabled
	if s.enableTxHashLogging {
		log.Info("processing sendRawTransaction",
			"tx_hash", tx.Hash(),
			"method", req.Method,
			"req_id", GetReqID(ctx),
			"auth", GetAuthCtx(ctx),
			"chain_id", tx.ChainId(),
			"nonce", tx.Nonce(),
		)
	}

	return tx, nil
}

func isAllowedChainId(allowedChainIds []*big.Int, chainId *big.Int) bool {
	if len(allowedChainIds) == 0 {
		return true
	}
	for _, id := range allowedChainIds {
		if chainId.Cmp(id) == 0 {
			return true
		}
	}
	return false
}

func setCacheHeader(w http.ResponseWriter, cached bool) {
	if cached {
		w.Header().Set(cacheStatusHdr, "HIT")
	} else {
		w.Header().Set(cacheStatusHdr, "MISS")
	}
}

func writeRPCError(ctx context.Context, w http.ResponseWriter, id json.RawMessage, err error) {
	var res *RPCRes
	if r, ok := err.(*RPCErr); ok {
		res = NewRPCErrorRes(id, r)
	} else {
		res = NewRPCErrorRes(id, ErrInternal)
	}
	writeRPCRes(ctx, w, res)
}

func writeRPCRes(ctx context.Context, w http.ResponseWriter, res *RPCRes) {
	statusCode := 200
	if res.IsError() && res.Error.HTTPErrorCode != 0 {
		statusCode = res.Error.HTTPErrorCode
	}

	w.Header().Set("content-type", "application/json")
	w.WriteHeader(statusCode)
	ww := &recordLenWriter{Writer: w}
	enc := json.NewEncoder(ww)
	if err := enc.Encode(res); err != nil {
		log.Error("error writing rpc response", "err", err)
		RecordRPCError(ctx, BackendProxyd, MethodUnknown, err)
		return
	}
	httpResponseCodesTotal.WithLabelValues(strconv.Itoa(statusCode)).Inc()
	RecordResponsePayloadSize(ctx, ww.Len)
}

func writeBatchRPCRes(ctx context.Context, w http.ResponseWriter, res []*RPCRes) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(200)
	ww := &recordLenWriter{Writer: w}
	enc := json.NewEncoder(ww)
	if err := enc.Encode(res); err != nil {
		log.Error("error writing batch rpc response", "err", err)
		RecordRPCError(ctx, BackendProxyd, MethodUnknown, err)
		return
	}
	// A batch envelope is always HTTP 200 — per-element outcomes are invisible to
	// this metric by construction, so a batch in which every element failed still
	// counts here as a 200. proxyd_rpc_calls_total is the per-element view.
	httpResponseCodesTotal.WithLabelValues(statusCodeOK).Inc()
	RecordResponsePayloadSize(ctx, ww.Len)
}

func instrumentedHdlr(h http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		respTimer := prometheus.NewTimer(httpRequestDurationSumm)
		h.ServeHTTP(w, r)
		respTimer.ObserveDuration()
	}
}

func GetAuthCtx(ctx context.Context) string {
	authUser, ok := ctx.Value(ContextKeyAuth).(string)
	if !ok {
		return "none"
	}

	return authUser
}

func GetOpTxProxyAuthHeader(ctx context.Context) string {
	auth, ok := ctx.Value(ContextKeyOpTxProxyAuth).(string)
	if !ok {
		return ""
	}
	return auth
}

func GetReqID(ctx context.Context) string {
	reqId, ok := ctx.Value(ContextKeyReqID).(string)
	if !ok {
		return ""
	}
	return reqId
}

// GetReqReceivedAt returns the wall-clock time the request was received at
// ingress, stamped by populateContext (HTTP) or per-message in the WS pump.
// It falls back to time.Now() when unset (internal or test callers) so the tx
// monitor never records a zero start time.
func GetReqReceivedAt(ctx context.Context) time.Time {
	if t, ok := ctx.Value(ContextKeyReqReceivedAt).(time.Time); ok {
		return t
	}
	return time.Now()
}

func GetClientIP(ctx context.Context) string {
	ip, ok := ctx.Value(ContextKeyClientIP).(string)
	if !ok {
		return ""
	}
	return ip
}

func GetXForwardedFor(ctx context.Context) string {
	xff, ok := ctx.Value(ContextKeyXForwardedFor).(string)
	if !ok {
		return ""
	}
	return xff
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

type recordLenWriter struct {
	io.Writer
	Len int
}

func (w *recordLenWriter) Write(p []byte) (n int, err error) {
	n, err = w.Writer.Write(p)
	w.Len += n
	return
}

type NoopRPCCache struct{}

func (n *NoopRPCCache) GetRPC(context.Context, *RPCReq) (*RPCRes, error) {
	return nil, nil
}

func (n *NoopRPCCache) PutRPC(context.Context, *RPCReq, *RPCRes) error {
	return nil
}

func truncate(str string, maxLen int) string {
	if maxLen == 0 {
		maxLen = maxRequestBodyLogLen
	}

	if len(str) > maxLen {
		return str[:maxLen] + "..."
	} else {
		return str
	}
}

type batchElem struct {
	Req   *RPCReq
	Index int
}

func createBatchRequest(elems []batchElem) []*RPCReq {
	batch := make([]*RPCReq, len(elems))
	for i := range elems {
		batch[i] = elems[i].Req
	}
	return batch
}
