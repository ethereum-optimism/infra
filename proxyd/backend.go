package proxyd

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sw "github.com/ethereum-optimism/infra/proxyd/pkg/avg-sliding-window"
	interopErrors "github.com/ethereum-optimism/optimism/op-core/interop"
	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/xaionaro-go/weightedshuffle"
	"golang.org/x/sync/semaphore"
)

const (
	JSONRPCVersion = "2.0"
	// JSONRPCErrorInternal is geth's implementation-defined server error code;
	// jsonRPCSpecInternalError is the JSON-RPC 2.0 spec "Internal error" code.
	// Both are treated as internal (non-verdict) errors.
	JSONRPCErrorInternal     = -32000
	jsonRPCSpecInternalError = -32603
	notFoundRpcError         = -32601
)

var (
	ErrParseErr = &RPCErr{
		Code:          -32700,
		Message:       "parse error",
		HTTPErrorCode: 400,
	}
	ErrInternal = &RPCErr{
		Code:          JSONRPCErrorInternal,
		Message:       "internal error",
		HTTPErrorCode: 500,
	}
	ErrMethodNotWhitelisted = &RPCErr{
		Code:          notFoundRpcError,
		Message:       "rpc method is not whitelisted",
		HTTPErrorCode: 403,
	}
	ErrBackendOffline = &RPCErr{
		Code:          JSONRPCErrorInternal - 10,
		Message:       "backend offline",
		HTTPErrorCode: 503,
	}
	ErrNoBackends = &RPCErr{
		Code:          JSONRPCErrorInternal - 11,
		Message:       "no backend is currently healthy to serve traffic",
		HTTPErrorCode: 503,
	}
	ErrBackendOverCapacity = &RPCErr{
		Code:          JSONRPCErrorInternal - 12,
		Message:       "backend is over capacity",
		HTTPErrorCode: 429,
	}
	ErrBackendBadResponse = &RPCErr{
		Code:          JSONRPCErrorInternal - 13,
		Message:       "backend returned an invalid response",
		HTTPErrorCode: 500,
	}
	// ErrWSBatchRejected answers the elements of a WS batch that was not
	// forwarded because another element in it was rejected.
	ErrWSBatchRejected      = ErrInvalidRequest("batch rejected: another request in the batch was rejected")
	ErrTooManyBatchRequests = &RPCErr{
		Code:    JSONRPCErrorInternal - 14,
		Message: "too many RPC calls in batch request",
		// 413 matches ErrRequestBodyTooLarge, the sibling "request is too big"
		// rejection, and is a client-visible change: this was previously HTTP 200.
		// Without an HTTPErrorCode this rejection was written as HTTP 200, so a
		// client whose every batch exceeds max_batch_size failed 100% of the time
		// while both proxyd_http_response_codes_total and (because the rejection
		// returns before handleBatchRPC) proxyd_rpc_calls_total reported health.
		HTTPErrorCode: 413,
	}
	ErrGatewayTimeout = &RPCErr{
		Code:          JSONRPCErrorInternal - 15,
		Message:       "gateway timeout",
		HTTPErrorCode: 504,
	}
	ErrOverRateLimit = &RPCErr{
		Code:          JSONRPCErrorInternal - 16,
		Message:       "over rate limit",
		HTTPErrorCode: 429,
	}
	ErrOverSenderRateLimit = &RPCErr{
		Code:          JSONRPCErrorInternal - 17,
		Message:       "sender is over rate limit",
		HTTPErrorCode: 429,
	}
	ErrNotHealthy = &RPCErr{
		Code:          JSONRPCErrorInternal - 18,
		Message:       "backend is currently not healthy to serve traffic",
		HTTPErrorCode: 503,
	}
	ErrRequestBodyTooLarge = &RPCErr{
		Code:          JSONRPCErrorInternal - 21,
		Message:       "request body too large",
		HTTPErrorCode: 413,
	}

	ErrBackendResponseTooLarge = &RPCErr{
		Code:          JSONRPCErrorInternal - 20,
		Message:       "backend response too large",
		HTTPErrorCode: 400,
	}

	ErrInteropAccessListOutOfBounds = &RPCErr{
		Code:          JSONRPCErrorInternal - 22,
		Message:       "access list out of bounds",
		HTTPErrorCode: 413,
	}

	ErrContextCanceled = &RPCErr{
		Code:          JSONRPCErrorInternal - 23,
		Message:       context.Canceled.Error(),
		HTTPErrorCode: 499,
	}

	ErrTooManyRequests = &RPCErr{
		Code:          JSONRPCErrorInternal - 24,
		Message:       "too many requests",
		HTTPErrorCode: 429,
	}

	ErrTransactionRejected = &RPCErr{
		Code:          JSONRPCErrorInternal - 100,
		Message:       "transaction rejected",
		HTTPErrorCode: 400,
	}

	// Out-of-range answers keep HTTP 200, as an execution client's do. -32001 is
	// EIP-1898's "Resource not found", which op-reth returns for an unknown block.
	ErrBlockNotFound = &RPCErr{
		Code:    -32001,
		Message: "block not found",
	}

	// What op-geth and op-reth return for an eth_getLogs range past their head.
	ErrBlockRangeBeyondHead = &RPCErr{
		Code:    -32602,
		Message: "block range extends beyond current head block",
	}

	ErrCLConsensusSyncNotReady = &RPCErr{
		Code:          JSONRPCErrorInternal - 25,
		Message:       "optimism_syncStatus not available",
		HTTPErrorCode: 503,
	}

	ErrBackendUnexpectedJSONRPC = errors.New("backend returned an unexpected JSON-RPC response")

	ErrConsensusGetReceiptsCantBeBatched = errors.New("consensus_getReceipts cannot be batched")
	ErrConsensusGetReceiptsInvalidTarget = errors.New("unsupported consensus_receipts_target")
)

/*
These adhere to the interop RPC error codes defined in the supervisor spec
Ref: https://github.com/ethereum-optimism/specs/blob/41a2ea8d362ac132ad2edf7f577bd393ec8beccc/specs/interop/supervisor.md
Summary:

	-3204XX DEADLINE_EXCEEDED errors
	  -320400 UNINITIALIZED_CHAIN_DATABASE
	-3205XX NOT_FOUND errors
	  -320500 SKIPPED_DATA
	  -320501 UNKNOWN_CHAIN
	-3206XX ALREADY_EXISTS errors
	  -320600 CONFLICTING_DATA
	  -320601 INEFFECTIVE_DATA
	-3209XX FAILED_PRECONDITION errors
	  -320900 OUT_OF_ORDER
	  -320901 AWAITING_REPLACEMENT_BLOCK
	-3210XX ABORTED errors
	  -321000 ITER_STOP
	-3211XX OUT_OF_RANGE errors
	  -321100 OUT_OF_SCOPE
	-3212XX UNIMPLEMENTED errors
	  -321200 CANNOT_GET_PARENT_OF_FIRST_BLOCK_IN_DB
	-3214XX UNAVAILABLE errors
	  -321401 FUTURE_DATA
	-3215XX DATA_LOSS errors
	  -321500 MISSED_DATA
	  -321501 DATA_CORRUPTION
*/
var interopRPCErrorMap = map[error]*RPCErr{
	interopErrors.ErrUninitialized: {
		Code:          -320400,
		HTTPErrorCode: 400,
	},
	interopErrors.ErrSkipped: {
		Code:          -320500,
		HTTPErrorCode: 422,
	},
	interopErrors.ErrUnknownChain: {
		Code:          -320501,
		HTTPErrorCode: 404,
	},
	interopErrors.ErrConflict: {
		Code:          -320600,
		HTTPErrorCode: 409,
	},
	interopErrors.ErrIneffective: {
		Code:          -320601,
		HTTPErrorCode: 422,
	},
	interopErrors.ErrOutOfOrder: {
		Code:          -320900,
		HTTPErrorCode: 409,
	},
	interopErrors.ErrAwaitReplacementBlock: {
		Code:          -320901,
		HTTPErrorCode: 409,
	},
	interopErrors.ErrStop: {
		Code:          -321000,
		HTTPErrorCode: 400,
	},
	interopErrors.ErrOutOfScope: {
		Code:          -321100,
		HTTPErrorCode: 400,
	},
	interopErrors.ErrPreviousToFirst: {
		Code:          -321200,
		HTTPErrorCode: 404,
	},
	interopErrors.ErrFuture: {
		Code:          -321401,
		HTTPErrorCode: 422,
	},
	interopErrors.ErrNotExact: {
		Code:          -321500,
		HTTPErrorCode: 404,
	},
	interopErrors.ErrDataCorruption: {
		Code:          -321501,
		HTTPErrorCode: 422,
	},
	interopErrors.ErrFailsafeEnabled: {
		Code:          interopErrors.GetErrorCode(interopErrors.ErrFailsafeEnabled), // dedicated failsafe code emitted by op-interop-filter
		HTTPErrorCode: 503,
	},
	errors.New("stopped acces-list check early"): {
		Code:          -32602, // invalid params
		HTTPErrorCode: 400,
	},
	errors.New("failed to read data"): {
		Code:          -32602, // invalid params
		HTTPErrorCode: 400,
	},
}

// interopRPCCodeToHTTP maps a known interop RPC code to its HTTP status,
// built once from interopRPCErrorMap. Codes shared across map entries (e.g.
// -32602) resolve to a single status; the value is informational for clients,
// not used for verdict classification.
var interopRPCCodeToHTTP = func() map[int]int {
	m := make(map[int]int, len(interopRPCErrorMap))
	for _, rpcErr := range interopRPCErrorMap {
		m[rpcErr.Code] = rpcErr.HTTPErrorCode
	}
	return m
}()

// httpCodeForInteropRPCCode returns the HTTP status for a filter JSON-RPC code.
// Known interop codes use their mapped status; any other rejection defaults to
// 400 (a definitive client-side rejection), not 500.
func httpCodeForInteropRPCCode(code int) int {
	if httpCode, ok := interopRPCCodeToHTTP[code]; ok {
		return httpCode
	}
	return 400
}

func ParseInteropError(err error) *RPCErr {
	var fallbackErr *RPCErr
	httpErr, isHTTPError := err.(rpc.HTTPError)
	if !isHTTPError {
		// A JSON-RPC error returned over HTTP 200 surfaces as an rpc.Error (not an
		// rpc.HTTPError). Read the filter's actual JSON-RPC code so failsafe
		// (-320602), invalid-params (-32602) and the interop filter codes are all
		// identified by code rather than collapsing to the -32000 fallback.
		var rpcErr rpc.Error
		if errors.As(err, &rpcErr) {
			code := rpcErr.ErrorCode()
			parsed := &RPCErr{
				Code:          code,
				Message:       err.Error(),
				HTTPErrorCode: httpCodeForInteropRPCCode(code),
			}
			if dataErr, ok := rpcErr.(rpc.DataError); ok {
				if data, marshalErr := json.Marshal(dataErr.ErrorData()); marshalErr == nil {
					parsed.Data = data
				}
			}
			return parsed
		}
		fallbackErr = &RPCErr{
			Code:          JSONRPCErrorInternal,
			Message:       err.Error(),
			HTTPErrorCode: 500,
		}
	} else {
		// if the underlying error is a JSON-RPC error, overwrite it with the inherent error message body
		var rpcErrJson rpcResJSON
		unmarshalErr := json.Unmarshal(httpErr.Body, &rpcErrJson)
		if unmarshalErr != nil {
			fallbackErr = ErrInvalidParams(string(httpErr.Body))
			fallbackErr.HTTPErrorCode = httpErr.StatusCode
		} else {
			// Code-keyed fast path: the dedicated failsafe code is authoritative
			// and routed independently of message wording.
			if rpcErrJson.Error.Code == interopErrors.GetErrorCode(interopErrors.ErrFailsafeEnabled) {
				return &RPCErr{
					Code:          interopErrors.GetErrorCode(interopErrors.ErrFailsafeEnabled),
					Message:       rpcErrJson.Error.Message,
					Data:          rpcErrJson.Error.Data,
					HTTPErrorCode: 503,
				}
			}

			fallbackErr = &RPCErr{
				Code:          rpcErrJson.Error.Code,
				Message:       rpcErrJson.Error.Message,
				Data:          rpcErrJson.Error.Data,
				HTTPErrorCode: httpErr.StatusCode,
			}

			err = errors.New(rpcErrJson.Error.Message)
		}
	}

	errStr := err.Error()
	for errSubStr, errCodes := range interopRPCErrorMap {
		if strings.Contains(errStr, errSubStr.Error()) {
			interopParsedErr := errCodes.Clone()
			interopParsedErr.Message = errStr
			return interopParsedErr
		}
	}
	return fallbackErr
}

func ErrInvalidRequest(msg string) *RPCErr {
	return &RPCErr{
		Code:          -32600,
		Message:       msg,
		HTTPErrorCode: 400,
	}
}

func ErrInvalidParams(msg string) *RPCErr {
	return &RPCErr{
		Code:          -32602,
		Message:       msg,
		HTTPErrorCode: 400,
	}
}

type Backend struct {
	Name                 string
	rpcURL               string
	receiptsTarget       string
	wsURL                string
	authUsername         string
	authPassword         string
	headers              map[string]string
	client               *LimitedHTTPClient
	dialer               *websocket.Dialer
	maxRetries           int
	maxResponseSize      int64
	maxRPS               int
	maxWSConns           int
	wsSem                *semaphore.Weighted
	outOfServiceInterval time.Duration
	stripTrailingXFF     bool
	proxydIP             string

	skipIsSyncingCheck bool
	skipPeerCountCheck bool
	forcedCandidate    bool

	safeBlockDriftThreshold      uint64
	finalizedBlockDriftThreshold uint64
	maxDegradedLatencyThreshold  time.Duration
	maxLatencyThreshold          time.Duration
	maxErrorRateThreshold        float64

	probeSpec    *ProbeSpec
	probeURL     string
	ProbeWorker  *ProbeWorker
	healthyProbe atomic.Bool

	latencySlidingWindow            *sw.AvgSlidingWindow
	networkRequestsSlidingWindow    *sw.AvgSlidingWindow
	intermittentErrorsSlidingWindow *sw.AvgSlidingWindow

	weight             int
	allowedStatusCodes []int
}

type BackendOpt func(b *Backend)

func WithBasicAuth(username, password string) BackendOpt {
	return func(b *Backend) {
		b.authUsername = username
		b.authPassword = password
	}
}

func WithAllowedStatusCodes(allowedStatusCodes []int) BackendOpt {
	return func(b *Backend) {
		b.allowedStatusCodes = allowedStatusCodes
	}
}

func WithHeaders(headers map[string]string) BackendOpt {
	return func(b *Backend) {
		b.headers = headers
	}
}

func WithTimeout(timeout time.Duration) BackendOpt {
	return func(b *Backend) {
		b.client.Timeout = timeout
	}
}

func WithMaxRetries(retries int) BackendOpt {
	return func(b *Backend) {
		b.maxRetries = retries
	}
}

func WithMaxResponseSize(size int64) BackendOpt {
	return func(b *Backend) {
		b.maxResponseSize = size
	}
}

func WithOutOfServiceDuration(interval time.Duration) BackendOpt {
	return func(b *Backend) {
		b.outOfServiceInterval = interval
	}
}

func WithMaxRPS(maxRPS int) BackendOpt {
	return func(b *Backend) {
		b.maxRPS = maxRPS
	}
}

func WithMaxWSConns(maxConns int) BackendOpt {
	return func(b *Backend) {
		b.maxWSConns = maxConns
		b.wsSem = semaphore.NewWeighted(int64(maxConns))
	}
}

func WithTLSConfig(tlsConfig *tls.Config) BackendOpt {
	return func(b *Backend) {
		if b.client.Transport == nil {
			b.client.Transport = &http.Transport{}
		}
		b.client.Transport.(*http.Transport).TLSClientConfig = tlsConfig
	}
}

// WithDialTimeout bounds TCP connect time, so a backend that drops SYNs (e.g. a Service
// with no endpoints) fails over quickly instead of hanging for Go's 30s dial timeout.
// Apply after WithTLSConfig so both land on the same transport.
func WithDialTimeout(timeout time.Duration) BackendOpt {
	return func(b *Backend) {
		if timeout <= 0 {
			return
		}
		if b.client.Transport == nil {
			b.client.Transport = http.DefaultTransport.(*http.Transport).Clone()
		}
		t, ok := b.client.Transport.(*http.Transport)
		if !ok {
			log.Warn("cannot set dial timeout on non-standard backend transport", "name", b.Name)
			return
		}
		t.DialContext = (&net.Dialer{
			Timeout:   timeout,
			KeepAlive: 30 * time.Second,
		}).DialContext
	}
}

func WithStrippedTrailingXFF() BackendOpt {
	return func(b *Backend) {
		b.stripTrailingXFF = true
	}
}

func WithProxydIP(ip string) BackendOpt {
	return func(b *Backend) {
		b.proxydIP = ip
	}
}

func WithSkipIsSyncingCheck(skipIsSyncingCheck bool) BackendOpt {
	return func(b *Backend) {
		b.skipIsSyncingCheck = skipIsSyncingCheck
	}
}

func WithSafeBlockDriftThreshold(safeBlockDriftThreshold uint64) BackendOpt {
	return func(b *Backend) {
		b.safeBlockDriftThreshold = safeBlockDriftThreshold
	}
}

func WithFinalizedBlockDriftThreshold(finalizedBlockDriftThreshold uint64) BackendOpt {
	return func(b *Backend) {
		b.finalizedBlockDriftThreshold = finalizedBlockDriftThreshold
	}
}

func WithConsensusSkipPeerCountCheck(skipPeerCountCheck bool) BackendOpt {
	return func(b *Backend) {
		b.skipPeerCountCheck = skipPeerCountCheck
	}
}

func WithConsensusForcedCandidate(forcedCandidate bool) BackendOpt {
	return func(b *Backend) {
		b.forcedCandidate = forcedCandidate
	}
}

func WithWeight(weight int) BackendOpt {
	return func(b *Backend) {
		b.weight = weight
	}
}

func WithMaxDegradedLatencyThreshold(maxDegradedLatencyThreshold time.Duration) BackendOpt {
	return func(b *Backend) {
		b.maxDegradedLatencyThreshold = maxDegradedLatencyThreshold
	}
}

func WithMaxLatencyThreshold(maxLatencyThreshold time.Duration) BackendOpt {
	return func(b *Backend) {
		b.maxLatencyThreshold = maxLatencyThreshold
	}
}

func WithMaxErrorRateThreshold(maxErrorRateThreshold float64) BackendOpt {
	return func(b *Backend) {
		b.maxErrorRateThreshold = maxErrorRateThreshold
	}
}

func WithConsensusReceiptTarget(receiptsTarget string) BackendOpt {
	return func(b *Backend) {
		b.receiptsTarget = receiptsTarget
	}
}

func WithIntermittentNetworkErrorSlidingWindow(sw *sw.AvgSlidingWindow) BackendOpt {
	return func(b *Backend) {
		b.intermittentErrorsSlidingWindow = sw
	}
}

func WithProbe(probeURL string, probeFailureThreshold int, probeSuccessThreshold int, probePeriodSeconds int, probeTimeoutSeconds int) BackendOpt {
	return func(b *Backend) {
		b.probeURL = probeURL
		probeSpec := ProbeSpec{
			// default values
			FailureThreshold: 1,
			SuccessThreshold: 2,
			Period:           4 * time.Second,
			Timeout:          1 * time.Second,
		}
		if probeFailureThreshold > 0 {
			probeSpec.FailureThreshold = probeFailureThreshold
		}
		if probeSuccessThreshold > 0 {
			probeSpec.SuccessThreshold = probeSuccessThreshold
		}
		if probePeriodSeconds > 0 {
			probeSpec.Period = time.Duration(probePeriodSeconds) * time.Second
		}
		if probeTimeoutSeconds > 0 {
			probeSpec.Timeout = time.Duration(probeTimeoutSeconds) * time.Second
		}
		b.probeSpec = &probeSpec
	}
}

type indexedReqRes struct {
	index int
	req   *RPCReq
	res   *RPCRes
}

const proxydHealthzMethod = "proxyd_healthz"

const ConsensusGetReceiptsMethod = "consensus_getReceipts"

const ReceiptsTargetDebugGetRawReceipts = "debug_getRawReceipts"
const ReceiptsTargetAlchemyGetTransactionReceipts = "alchemy_getTransactionReceipts"
const ReceiptsTargetParityGetTransactionReceipts = "parity_getBlockReceipts"
const ReceiptsTargetEthGetTransactionReceipts = "eth_getBlockReceipts"

type ConsensusGetReceiptsResult struct {
	Method string      `json:"method"`
	Result interface{} `json:"result"`
}

// BlockHashOrNumberParameter is a non-conventional wrapper used by alchemy_getTransactionReceipts
type BlockHashOrNumberParameter struct {
	BlockHash   *common.Hash     `json:"blockHash"`
	BlockNumber *rpc.BlockNumber `json:"blockNumber"`
}

func NewBackend(
	name string,
	rpcURL string,
	wsURL string,
	rpcSemaphore *semaphore.Weighted,
	opts ...BackendOpt,
) *Backend {
	backend := &Backend{
		Name:            name,
		rpcURL:          rpcURL,
		wsURL:           wsURL,
		maxResponseSize: math.MaxInt64,
		client: &LimitedHTTPClient{
			Client:      http.Client{Timeout: 5 * time.Second},
			sem:         rpcSemaphore,
			backendName: name,
		},
		dialer: &websocket.Dialer{},

		maxLatencyThreshold:         10 * time.Second,
		maxDegradedLatencyThreshold: 5 * time.Second,
		maxErrorRateThreshold:       0.5,

		latencySlidingWindow:            sw.NewSlidingWindow(),
		networkRequestsSlidingWindow:    sw.NewSlidingWindow(),
		intermittentErrorsSlidingWindow: sw.NewSlidingWindow(),
		allowedStatusCodes:              []int{400, 413}, // Alchemy returns a 400 on bad JSONs, and Quicknode returns a 413 on too large requests

	}
	backend.healthyProbe.Store(true)

	backend.Override(opts...)

	if !backend.stripTrailingXFF && backend.proxydIP == "" {
		log.Warn("proxied requests' XFF header will not contain the proxyd ip address")
	}

	return backend
}

func (b *Backend) Override(opts ...BackendOpt) {
	for _, opt := range opts {
		opt(b)
	}
}

func (b *Backend) Forward(ctx context.Context, reqs []*RPCReq, isBatch bool) ([]*RPCRes, error) {
	return b.ForwardWithSource(ctx, reqs, isBatch, RPCRequestSourceHTTP)
}

func (b *Backend) ForwardWithSource(ctx context.Context, reqs []*RPCReq, isBatch bool, source string) ([]*RPCRes, error) {
	var lastError error
	// <= to account for the first attempt not technically being
	// a retry
	for i := 0; i <= b.maxRetries; i++ {
		RecordBatchRPCForward(ctx, b.Name, reqs, source)
		metricLabelMethod := reqs[0].Method
		if isBatch {
			metricLabelMethod = MethodBatch
		}
		timer := prometheus.NewTimer(
			rpcBackendRequestDurationSumm.WithLabelValues(
				b.Name,
				metricLabelMethod,
				strconv.FormatBool(isBatch),
			),
		)

		log.Trace(
			"forwarding request to backend",
			"name", b.Name,
			"req_id", GetReqID(ctx),
			"attempt_count", i+1,
			"max_attempts", b.maxRetries+1,
			"method", metricLabelMethod,
		)
		res, err := b.doForward(ctx, reqs, isBatch)
		switch err {
		case nil: // do nothing
		case ErrBackendResponseTooLarge:
			log.Warn(
				"backend response too large",
				"name", b.Name,
				"req_id", GetReqID(ctx),
				"max", b.maxResponseSize,
				"method", metricLabelMethod,
			)
			RecordBatchRPCError(ctx, b.Name, reqs, err)
		case ErrConsensusGetReceiptsCantBeBatched:
			log.Warn(
				"Received unsupported batch request for consensus_getReceipts",
				"name", b.Name,
				"req_id", GetReqID(ctx),
				"err", err,
			)
		case ErrConsensusGetReceiptsInvalidTarget:
			log.Error(
				"Unsupported consensus_receipts_target for consensus_getReceipts",
				"name", b.Name,
				"req_id", GetReqID(ctx),
				"err", err,
			)
		// ErrBackendUnexpectedJSONRPC occurs because infura responds with a single JSON-RPC object
		// to a batch request whenever any Request Object in the batch would induce a partial error.
		// We don't label the backend offline in this case. But the error is still returned to
		// callers so failover can occur if needed.
		case ErrBackendUnexpectedJSONRPC:
			log.Debug(
				"Received unexpected JSON-RPC response",
				"name", b.Name,
				"req_id", GetReqID(ctx),
				"err", err,
			)
		case ErrContextCanceled:
			// return immediately on client cancellation
			log.Debug("context canceled while forwarding request",
				"name", b.Name,
				"req_id", GetReqID(ctx),
				"err", err,
			)
			return nil, err
		default:
			lastError = err
			log.Warn(
				"backend request failed, trying again",
				"name", b.Name,
				"req_id", GetReqID(ctx),
				"err", err,
				"method", metricLabelMethod,
				"attempt_count", i+1,
				"max_attempts", b.maxRetries+1,
			)
			timer.ObserveDuration()
			RecordBatchRPCError(ctx, b.Name, reqs, err)
			// perform a backoff if there are more retries for this backend
			if i < b.maxRetries {
				sleepContext(ctx, calcBackoff(i))
			}
			continue
		}
		timer.ObserveDuration()

		MaybeRecordErrorsInRPCRes(ctx, b.Name, reqs, res)
		return res, err
	}

	return nil, wrapErr(lastError, "permanent error forwarding request")
}

func (b *Backend) ProxyWS(clientConn *websocket.Conn, methodWhitelist *StringSet, serverReadLimit int64) (*WSProxier, error) {
	if b.wsSem != nil && !b.wsSem.TryAcquire(1) {
		return nil, ErrBackendOverCapacity
	}
	acquiredWSConn := b.wsSem != nil

	backendConn, _, err := b.dialer.Dial(b.wsURL, nil) // nolint:bodyclose
	if err != nil {
		if acquiredWSConn {
			b.wsSem.Release(1)
		}
		log.Warn("error dialing websocket backend", "backend", b.Name, "err", err)
		return nil, wrapErr(err, "error dialing backend")
	}
	if b.maxResponseSize != 0 {
		backendConn.SetReadLimit(b.maxResponseSize)
	} else {
		backendConn.SetReadLimit(serverReadLimit)
	}

	activeBackendWsConnsGauge.WithLabelValues(b.Name).Inc()
	return NewWSProxier(b, clientConn, backendConn, methodWhitelist, func() {
		if acquiredWSConn {
			b.wsSem.Release(1)
		}
	}), nil
}

// ForwardRPC makes a call directly to a backend and populate the response into `res`
func (b *Backend) ForwardRPC(ctx context.Context, res *RPCRes, id string, method string, params ...any) error {
	jsonParams, err := json.Marshal(params)
	if err != nil {
		return err
	}

	rpcReq := RPCReq{
		JSONRPC: JSONRPCVersion,
		Method:  method,
		Params:  jsonParams,
		ID:      []byte(id),
	}

	slicedRes, err := b.doForward(ctx, []*RPCReq{&rpcReq}, false)
	if err != nil {
		return err
	}

	if len(slicedRes) != 1 {
		return fmt.Errorf("unexpected response len for non-batched request (len != 1)")
	}
	if slicedRes[0].IsError() {
		return slicedRes[0].Error
	}

	*res = *(slicedRes[0])
	return nil
}

func (b *Backend) doForward(ctx context.Context, rpcReqs []*RPCReq, isBatch bool) ([]*RPCRes, error) {
	// we are concerned about network error rates, so we record 1 request independently of how many are in the batch
	b.networkRequestsSlidingWindow.Incr()

	translatedReqs := make(map[string]*RPCReq, len(rpcReqs))
	// translate consensus_getReceipts to receipts target
	// right now we only support non-batched
	if isBatch {
		for _, rpcReq := range rpcReqs {
			if rpcReq.Method == ConsensusGetReceiptsMethod {
				return nil, ErrConsensusGetReceiptsCantBeBatched
			}
		}
	} else {
		for _, rpcReq := range rpcReqs {
			if rpcReq.Method == ConsensusGetReceiptsMethod {
				translatedReqs[string(rpcReq.ID)] = rpcReq
				rpcReq.Method = b.receiptsTarget
				var reqParams []rpc.BlockNumberOrHash
				err := json.Unmarshal(rpcReq.Params, &reqParams)
				if err != nil {
					return nil, ErrInvalidRequest("invalid request")
				}

				var translatedParams []byte
				switch rpcReq.Method {
				case ReceiptsTargetDebugGetRawReceipts,
					ReceiptsTargetEthGetTransactionReceipts,
					ReceiptsTargetParityGetTransactionReceipts:
					// conventional methods use an array of strings having either block number or block hash
					// i.e. ["0xc6ef2fc5426d6ad6fd9e2a26abeab0aa2411b7ab17f30a99d3cb96aed1d1055b"]
					params := make([]string, 1)
					if reqParams[0].BlockNumber != nil {
						params[0] = reqParams[0].BlockNumber.String()
					} else {
						params[0] = reqParams[0].BlockHash.Hex()
					}
					translatedParams = mustMarshalJSON(params)
				case ReceiptsTargetAlchemyGetTransactionReceipts:
					// alchemy uses an array of object with either block number or block hash
					// i.e. [{ blockHash: "0xc6ef2fc5426d6ad6fd9e2a26abeab0aa2411b7ab17f30a99d3cb96aed1d1055b" }]
					params := make([]BlockHashOrNumberParameter, 1)
					if reqParams[0].BlockNumber != nil {
						params[0].BlockNumber = reqParams[0].BlockNumber
					} else {
						params[0].BlockHash = reqParams[0].BlockHash
					}
					translatedParams = mustMarshalJSON(params)
				default:
					return nil, ErrConsensusGetReceiptsInvalidTarget
				}

				rpcReq.Params = translatedParams
			}
		}
	}

	isSingleElementBatch := len(rpcReqs) == 1

	// Single element batches are unwrapped before being sent
	// since Alchemy handles single requests better than batches.
	var body []byte
	if isSingleElementBatch {
		body = mustMarshalJSON(rpcReqs[0])
	} else {
		body = mustMarshalJSON(rpcReqs)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", b.rpcURL, bytes.NewReader(body))
	if err != nil {
		b.intermittentErrorsSlidingWindow.Incr()
		RecordBackendNetworkErrorRateSlidingWindow(b, b.ErrorRate())
		return nil, wrapErr(err, "error creating backend request")
	}

	if b.authPassword != "" {
		httpReq.SetBasicAuth(b.authUsername, b.authPassword)
	}

	opTxProxyAuth := GetOpTxProxyAuthHeader(ctx)
	if opTxProxyAuth != "" {
		httpReq.Header.Set(DefaultOpTxProxyAuthHeader, opTxProxyAuth)
	}

	xForwardedFor := GetXForwardedFor(ctx)
	if b.stripTrailingXFF {
		xForwardedFor = GetClientIP(ctx)
	} else if b.proxydIP != "" {
		xForwardedFor = fmt.Sprintf("%s, %s", xForwardedFor, b.proxydIP)
	}

	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("X-Forwarded-For", xForwardedFor)

	for name, value := range b.headers {
		httpReq.Header.Set(name, value)
	}

	start := time.Now()
	httpRes, err := b.client.DoLimited(httpReq)
	if httpRes != nil && httpRes.Body != nil {
		defer httpRes.Body.Close()
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, ErrTooManyRequests) {
			b.intermittentErrorsSlidingWindow.Incr()
			RecordBackendNetworkErrorRateSlidingWindow(b, b.ErrorRate())
		}
		if errors.Is(err, ErrContextCanceled) {
			return nil, err
		}
		return nil, wrapErr(err, "error in backend request")
	}

	metricLabelMethod := rpcReqs[0].Method
	if isBatch {
		metricLabelMethod = MethodBatch
	}
	rpcBackendHTTPResponseCodesTotal.WithLabelValues(
		GetAuthCtx(ctx),
		b.Name,
		metricLabelMethod,
		strconv.Itoa(httpRes.StatusCode),
		strconv.FormatBool(isBatch),
	).Inc()

	// if the response in unsuccessful and its status code is unexpected, consider that as an unhealthy backend
	if httpRes.StatusCode != 200 && !slices.Contains(b.allowedStatusCodes, httpRes.StatusCode) {
		b.intermittentErrorsSlidingWindow.Incr()
		RecordBackendNetworkErrorRateSlidingWindow(b, b.ErrorRate())
		return nil, fmt.Errorf("response code %d", httpRes.StatusCode)
	}

	resB, err := io.ReadAll(LimitReader(httpRes.Body, b.maxResponseSize))
	if errors.Is(err, ErrLimitReaderOverLimit) {
		return nil, ErrBackendResponseTooLarge
	}
	if err != nil {
		b.intermittentErrorsSlidingWindow.Incr()
		RecordBackendNetworkErrorRateSlidingWindow(b, b.ErrorRate())
		return nil, wrapErr(err, "error reading response body")
	}

	var rpcRes []*RPCRes
	if isSingleElementBatch {
		var singleRes RPCRes
		if err := json.Unmarshal(resB, &singleRes); err != nil {
			return nil, ErrBackendBadResponse
		}
		rpcRes = []*RPCRes{
			&singleRes,
		}
	} else {
		if err := json.Unmarshal(resB, &rpcRes); err != nil {
			// Infura may return a single JSON-RPC response if, for example, the batch contains a request for an unsupported method
			// Such replies are caused by the client's batch, so they do not count against the backend's health.
			if responseIsNotBatched(resB) {
				return nil, ErrBackendUnexpectedJSONRPC
			}
			b.intermittentErrorsSlidingWindow.Incr()
			RecordBackendNetworkErrorRateSlidingWindow(b, b.ErrorRate())
			return nil, ErrBackendBadResponse
		}
	}

	// Backends drop batch elements they cannot parse, so a short reply may be caused by
	// the client's batch and does not count against the backend's health. Extra
	// elements are a backend fault.
	if len(rpcRes) > len(rpcReqs) {
		b.intermittentErrorsSlidingWindow.Incr()
		RecordBackendNetworkErrorRateSlidingWindow(b, b.ErrorRate())
		return nil, ErrBackendUnexpectedJSONRPC
	}
	if len(rpcRes) < len(rpcReqs) {
		return nil, ErrBackendUnexpectedJSONRPC
	}

	// a null element in a batch response unmarshals to a nil *RPCRes
	for _, res := range rpcRes {
		if res == nil {
			b.intermittentErrorsSlidingWindow.Incr()
			RecordBackendNetworkErrorRateSlidingWindow(b, b.ErrorRate())
			return nil, ErrBackendBadResponse
		}
	}

	// capture the HTTP status code in the response. this will only
	// ever be 400 given the status check on line 318 above.
	if httpRes.StatusCode != 200 {
		for _, res := range rpcRes {
			res.Error.HTTPErrorCode = httpRes.StatusCode
		}
	}
	duration := time.Since(start)
	b.latencySlidingWindow.Add(float64(duration))
	RecordBackendNetworkLatencyAverageSlidingWindow(b, time.Duration(b.latencySlidingWindow.Avg()))
	RecordBackendNetworkErrorRateSlidingWindow(b, b.ErrorRate())

	// enrich the response with the actual request method
	for _, res := range rpcRes {
		translatedReq, exist := translatedReqs[string(res.ID)]
		if exist {
			res.Result = ConsensusGetReceiptsResult{
				Method: translatedReq.Method,
				Result: res.Result,
			}
		}
	}

	sortBatchRPCResponse(rpcReqs, rpcRes)

	return rpcRes, nil
}

// IsHealthy checks if the backend is able to serve traffic, based on dynamic parameters
func (b *Backend) IsHealthy() bool {
	if !b.IsProbeHealthy() {
		return false
	}
	errorRate := b.ErrorRate()
	avgLatency := time.Duration(b.latencySlidingWindow.Avg())
	if errorRate >= b.maxErrorRateThreshold {
		return false
	}
	if avgLatency >= b.maxLatencyThreshold {
		return false
	}
	return true
}

func (b *Backend) IsProbeHealthy() bool {
	if b.probeSpec == nil {
		return true
	}
	return b.healthyProbe.Load()
}

func (b *Backend) SetProbeHealth(healthy bool) {
	if b.probeSpec == nil {
		return
	}
	b.healthyProbe.Store(healthy)
}

// ErrorRate returns the instant error rate of the backend
func (b *Backend) ErrorRate() (errorRate float64) {
	// we only really start counting the error rate after a minimum of 10 requests
	// this is to avoid false positives when the backend is just starting up
	if b.networkRequestsSlidingWindow.Sum() >= 10 {
		errorRate = b.intermittentErrorsSlidingWindow.Sum() / b.networkRequestsSlidingWindow.Sum()
	}
	return errorRate
}

// IsDegraded checks if the backend is serving traffic in a degraded state (i.e. used as a last resource)
func (b *Backend) IsDegraded() bool {
	avgLatency := time.Duration(b.latencySlidingWindow.Avg())
	return avgLatency >= b.maxDegradedLatencyThreshold
}

func responseIsNotBatched(b []byte) bool {
	var r RPCRes
	return json.Unmarshal(b, &r) == nil
}

// sortBatchRPCResponse sorts the RPCRes slice according to the position of its corresponding ID in the RPCReq slice
func sortBatchRPCResponse(req []*RPCReq, res []*RPCRes) {
	pos := make(map[string]int, len(req))
	for i, r := range req {
		key := string(r.ID)
		if _, ok := pos[key]; ok {
			panic("bug! detected requests with duplicate IDs")
		}
		pos[key] = i
	}

	sort.Slice(res, func(i, j int) bool {
		l := res[i].ID
		r := res[j].ID
		return pos[string(l)] < pos[string(r)]
	})
}

type BackendGroup struct {
	Name                   string
	Backends               []*Backend
	WeightedRouting        bool
	Consensus              *ConsensusPoller
	FallbackBackends       map[string]bool
	routingStrategy        RoutingStrategy
	multicallRPCErrorCheck bool
	multicallTimeout       time.Duration
	maxBlockRange          uint64
}

func (bg *BackendGroup) GetRoutingStrategy() RoutingStrategy {
	return bg.routingStrategy
}

func (bg *BackendGroup) Fallbacks() []*Backend {
	fallbacks := []*Backend{}
	for _, a := range bg.Backends {
		if fallback, ok := bg.FallbackBackends[a.Name]; ok && fallback {
			fallbacks = append(fallbacks, a)
		}
	}
	return fallbacks
}

func (bg *BackendGroup) Primaries() []*Backend {
	primaries := []*Backend{}
	for _, a := range bg.Backends {
		fallback, ok := bg.FallbackBackends[a.Name]
		if ok && !fallback {
			primaries = append(primaries, a)
		}
	}
	return primaries
}

// NOTE: BackendGroup Forward contains the log for balancing with consensus aware
func (bg *BackendGroup) Forward(ctx context.Context, rpcReqs []*RPCReq, isBatch bool) ([]*RPCRes, string, error) {
	return bg.ForwardWithSource(ctx, rpcReqs, isBatch, RPCRequestSourceHTTP)
}

func (bg *BackendGroup) ForwardWithSource(ctx context.Context, rpcReqs []*RPCReq, isBatch bool, source string) ([]*RPCRes, string, error) {
	if len(rpcReqs) == 0 {
		return nil, "", nil
	}

	backends := bg.orderedBackendsForRequest()

	overriddenResponses := make([]*indexedReqRes, 0)
	rewrittenReqs := make([]*RPCReq, 0, len(rpcReqs))

	// When routing_strategy is set to `consensus_aware` the backend group acts as a load balancer
	// serving traffic from any backend that agrees in the consensus group
	// We also rewrite block tags to enforce compliance with consensus
	if bg.Consensus != nil {
		rpcReqs, overriddenResponses = bg.OverwriteConsensusResponses(rpcReqs, overriddenResponses, rewrittenReqs)
	} else if bg.maxBlockRange > 0 {
		rpcReqs, overriddenResponses = bg.OverwriteNonConsensusRequests(rpcReqs, overriddenResponses)
	}

	rpcRequestsTotal.Inc()

	// If every request was overridden, skip backend forwarding — no RPCs to forward.
	if len(rpcReqs) == 0 {
		return OverrideResponses(nil, overriddenResponses), "", nil
	}

	// When routing_strategy is set to 'multicall' the request will be forward to all backends
	// and return the first successful response
	if bg.GetRoutingStrategy() == MulticallRoutingStrategy && isValidMulticallTx(rpcReqs) && !isBatch {
		backendResp := bg.ExecuteMulticall(ctx, rpcReqs, source)
		return backendResp.RPCRes, backendResp.ServedBy, backendResp.error
	}

	ch := make(chan BackendGroupRPCResponse)
	go func() {
		defer close(ch)
		backendResp := bg.ForwardRequestToBackendGroup(rpcReqs, backends, ctx, isBatch, source)
		if backendResp.error != nil && errors.Is(backendResp.error, ErrNoBackends) {
			RecordUnserviceableRequest(ctx, source)
		}
		ch <- *backendResp
	}()
	backendResp := <-ch

	if backendResp.error != nil {
		log.Error("error serving requests",
			"req_id", GetReqID(ctx),
			"auth", GetAuthCtx(ctx),
			"err", backendResp.error,
		)
		return backendResp.RPCRes, backendResp.ServedBy, backendResp.error
	}

	// re-apply overridden responses
	log.Trace("successfully served request overriding responses",
		"req_id", GetReqID(ctx),
		"auth", GetAuthCtx(ctx),
	)
	res := OverrideResponses(backendResp.RPCRes, overriddenResponses)
	return res, backendResp.ServedBy, backendResp.error
}

func isValidMulticallTx(rpcReqs []*RPCReq) bool {
	if len(rpcReqs) == 1 {
		if rpcReqs[0].Method == "eth_sendRawTransaction" {
			return true
		}
	}
	return false
}

// Using special struct since servedBy may not be populated if error occurs
type multicallTuple struct {
	response    *BackendGroupRPCResponse
	backendName string
}

// Note: rpcReqs should only contain 1 request of 'sendRawTransactions'
func (bg *BackendGroup) ExecuteMulticall(ctx context.Context, rpcReqs []*RPCReq, source string) *BackendGroupRPCResponse {
	// Create ctx without cancel so background tasks process
	// after original request returns
	bgCtx := context.WithoutCancel(ctx)

	log.Info("executing multicall routing strategy",
		"req_id", GetReqID(bgCtx),
		"auth", GetAuthCtx(bgCtx),
	)
	backends := bg.multicallBackends(bgCtx)
	var wg sync.WaitGroup
	// buffered so senders never block once a reply has been returned
	ch := make(chan *multicallTuple, len(backends))
	for _, backend := range backends {
		wg.Add(1)
		go bg.MulticallRequest(backend, rpcReqs, &wg, bgCtx, ch, source)
	}

	go func() {
		wg.Wait()
		log.Debug("closing multicall channel",
			"req_id", GetReqID(bgCtx),
			"auth", GetAuthCtx(bgCtx),
		)
		close(ch)
	}()

	resp, unserviceable := bg.ProcessMulticallResponses(ch, bgCtx, len(backends))
	// resp.error != nil is kinda redundant (but still kept it as a fail safe) as unserviceable can only be true for a negative response
	if resp.error != nil && unserviceable {
		RecordUnserviceableRequest(bgCtx, source)
	}
	return resp
}

// multicallBackends returns the healthy backends of the group, or all of them
// if none are healthy, so a transaction is never dropped. A skipped backend gets
// no multicall traffic, so it is retried only once its errors age out of its
// error-rate window, as with fallback and consensus routing.
func (bg *BackendGroup) multicallBackends(ctx context.Context) []*Backend {
	healthy := make([]*Backend, 0, len(bg.Backends))
	var unhealthy []string
	for _, be := range bg.Backends {
		if be.IsHealthy() {
			healthy = append(healthy, be)
		} else {
			unhealthy = append(unhealthy, be.Name)
		}
	}
	if len(healthy) == 0 {
		log.Warn("no healthy multicall backends, sending to all",
			"req_id", GetReqID(ctx),
			"auth", GetAuthCtx(ctx),
		)
		return bg.Backends
	}
	if len(unhealthy) > 0 {
		log.Warn("skipping unhealthy multicall backends",
			"req_id", GetReqID(ctx),
			"auth", GetAuthCtx(ctx),
			"backends", strings.Join(unhealthy, ","),
		)
		for _, name := range unhealthy {
			RecordBackendGroupMulticallSkipped(bg, name)
		}
	}
	return healthy
}

func (bg *BackendGroup) MulticallRequest(backend *Backend, rpcReqs []*RPCReq, wg *sync.WaitGroup, ctx context.Context, ch chan *multicallTuple, source string) {
	defer wg.Done()
	log.Debug("forwarding multicall request to backend",
		"req_id", GetReqID(ctx),
		"auth", GetAuthCtx(ctx),
		"backend", backend.Name,
	)

	RecordBackendGroupMulticallRequest(bg, backend.Name)
	backendResp := bg.ForwardRequestToBackendGroup(rpcReqs, []*Backend{backend}, ctx, false, source)

	multicallResp := &multicallTuple{
		response:    backendResp,
		backendName: backend.Name,
	}

	log.Debug("placing multicall response into channel",
		"req_id", GetReqID(ctx),
		"auth", GetAuthCtx(ctx),
		"backend", backend.Name,
	)

	ch <- multicallResp

	log.Trace("placed multicall response into channel",
		"req_id", GetReqID(ctx),
		"auth", GetAuthCtx(ctx),
		"backend", backend.Name,
	)

	if backendResp.error != nil {
		log.Error("received multicall error response from backend",
			"req_id", GetReqID(ctx),
			"auth", GetAuthCtx(ctx),
			"backend", backend.Name,
			"error", backendResp.error.Error(),
		)
		RecordBackendGroupMulticallCompletion(bg, backend.Name, backendResp.error.Error())
	} else {
		RecordBackendGroupMulticallCompletion(bg, backend.Name, "nil")
	}
}

func (bg *BackendGroup) ProcessMulticallResponses(ch chan *multicallTuple, ctx context.Context, dispatched int) (resp *BackendGroupRPCResponse, unserviceable bool) {
	allBackendsUnserviceable := true
	var finalResp *BackendGroupRPCResponse
	i := 0

	// The timeout only bounds how long the client waits for an RPC-level reply;
	// it never turns a transport error into an early return, since the tx may
	// still be accepted by a slower backend.
	var timeoutC <-chan time.Time
	if bg.multicallTimeout > 0 {
		t := time.NewTimer(bg.multicallTimeout)
		defer t.Stop()
		timeoutC = t.C
	}
	timedOut := false

	for {
		var multicallResp *multicallTuple
		var ok bool
		select {
		case <-timeoutC:
			timeoutC = nil
			timedOut = true
			// The timeout metric is only recorded where the timeout cuts the wait
			// short, i.e. an RPC error reply is returned while other replies are
			// still pending. A request can still end with a successful reply after
			// the timer, or with the last reply, exactly as it would without one.
			if finalResp != nil && finalResp.error == nil {
				if i < dispatched {
					RecordBackendGroupMulticallTimeout(bg)
				}
				log.Warn("multicall timeout reached, returning RPC error reply",
					"req_id", GetReqID(ctx),
					"auth", GetAuthCtx(ctx),
					"served_by", finalResp.ServedBy,
					"response_count", i,
				)
				return finalResp, false
			}
			log.Debug("multicall timeout reached without an RPC-level reply, waiting for the first one",
				"req_id", GetReqID(ctx),
				"auth", GetAuthCtx(ctx),
				"response_count", i,
			)
			continue
		case multicallResp, ok = <-ch:
		}
		if !ok {
			// we didn't reach a successful response until the end of channel, so return the final (negative) response
			log.Trace("multicall response channel closed",
				"req_id", GetReqID(ctx),
				"auth", GetAuthCtx(ctx),
				"response_count", i,
			)
			if i > 0 {
				return finalResp, allBackendsUnserviceable
			}
			return &BackendGroupRPCResponse{
				RPCRes:   nil,
				ServedBy: "",
				error:    errors.New("no multicall response received"),
			}, allBackendsUnserviceable // in case of no response/backends, it's fair to assume the request was unserviceable
		}

		i++
		resp := multicallResp.response
		backendName := multicallResp.backendName

		if resp.error != nil {
			log.Error("received error response from multicall channel",
				"req_id", GetReqID(ctx),
				"auth", GetAuthCtx(ctx),
				"err", resp.error,
				"backend", backendName,
			)
			// an RPC-level reply from another backend is more useful to the
			// caller than this transport error, so don't overwrite it
			if finalResp == nil || finalResp.error != nil {
				finalResp = resp
			}
			if !errors.Is(resp.error, ErrNoBackends) {
				allBackendsUnserviceable = false
			}
			continue
		}

		// Assuming multicall doesn't support batch
		if bg.multicallRPCErrorCheck && resp.RPCRes[0].IsError() {
			finalResp = resp
			allBackendsUnserviceable = false // coz the backend served a response (just an RPC-level error)
			if timedOut {
				if i < dispatched {
					RecordBackendGroupMulticallTimeout(bg)
				}
				log.Warn("returning RPC error reply received after multicall timeout",
					"req_id", GetReqID(ctx),
					"auth", GetAuthCtx(ctx),
					"served_by", resp.ServedBy,
					"backend", backendName,
				)
				return finalResp, false
			}
			continue
		}

		log.Info("received successful response from multicall channel",
			"req_id", GetReqID(ctx),
			"auth", GetAuthCtx(ctx),
			"served_by", resp.ServedBy,
			"backend", backendName,
		)
		return resp, false // unserviceable is false because we received a successful response
	}
}

func (bg *BackendGroup) ProxyWS(ctx context.Context, clientConn *websocket.Conn, methodWhitelist *StringSet, serverReadLimit int64) (*WSProxier, error) {
	for _, back := range bg.orderedBackendsForRequest() {
		proxier, err := back.ProxyWS(clientConn, methodWhitelist, serverReadLimit)
		if errors.Is(err, ErrBackendOffline) {
			log.Warn(
				"skipping offline backend",
				"name", back.Name,
				"req_id", GetReqID(ctx),
				"auth", GetAuthCtx(ctx),
			)
			continue
		}
		if errors.Is(err, ErrBackendOverCapacity) {
			log.Warn(
				"skipping over-capacity backend",
				"name", back.Name,
				"req_id", GetReqID(ctx),
				"auth", GetAuthCtx(ctx),
			)
			continue
		}
		if err != nil {
			log.Warn(
				"error dialing ws backend",
				"name", back.Name,
				"req_id", GetReqID(ctx),
				"auth", GetAuthCtx(ctx),
				"err", err,
			)
			continue
		}
		return proxier, nil
	}

	return nil, ErrNoBackends
}

func weightedShuffle(backends []*Backend) {
	weight := func(i int) float64 {
		return float64(backends[i].weight)
	}

	weightedshuffle.ShuffleInplace(backends, weight, nil)
}

func (bg *BackendGroup) orderedBackendsForRequest() []*Backend {
	if bg.Consensus != nil {
		return bg.loadBalancedConsensusGroup()
	} else {
		healthy := make([]*Backend, 0, len(bg.Backends))
		unhealthy := make([]*Backend, 0, len(bg.Backends))
		for _, be := range bg.Backends {
			if be.IsHealthy() {
				healthy = append(healthy, be)
			} else {
				unhealthy = append(unhealthy, be)
			}
		}
		if bg.WeightedRouting {
			weightedShuffle(healthy)
			weightedShuffle(unhealthy)
		}
		return append(healthy, unhealthy...)
	}
}

func (bg *BackendGroup) loadBalancedConsensusGroup() []*Backend {
	cg := bg.Consensus.GetConsensusGroup()

	backendsHealthy := make([]*Backend, 0, len(cg))
	backendsDegraded := make([]*Backend, 0, len(cg))
	// separate into healthy, degraded and unhealthy backends
	for _, be := range cg {
		// unhealthy are filtered out and not attempted
		if !be.IsHealthy() {
			continue
		}
		if be.IsDegraded() {
			backendsDegraded = append(backendsDegraded, be)
			continue
		}
		backendsHealthy = append(backendsHealthy, be)
	}

	// shuffle both slices
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	r.Shuffle(len(backendsHealthy), func(i, j int) {
		backendsHealthy[i], backendsHealthy[j] = backendsHealthy[j], backendsHealthy[i]
	})
	r.Shuffle(len(backendsDegraded), func(i, j int) {
		backendsDegraded[i], backendsDegraded[j] = backendsDegraded[j], backendsDegraded[i]
	})

	if bg.WeightedRouting {
		weightedShuffle(backendsHealthy)
	}

	// healthy are put into a priority position
	// degraded backends are used as fallback
	backendsHealthy = append(backendsHealthy, backendsDegraded...)

	return backendsHealthy
}

func (bg *BackendGroup) Shutdown() {
	if bg.Consensus != nil {
		bg.Consensus.Shutdown()
	}
}

func calcBackoff(i int) time.Duration {
	jitter := float64(rand.Int63n(250))
	ms := math.Min(math.Pow(2, float64(i))*1000+jitter, 3000)
	return time.Duration(ms) * time.Millisecond
}

type WSProxier struct {
	backend               *Backend
	clientConn            *websocket.Conn
	clientConnMu          sync.Mutex
	backendConn           *websocket.Conn
	backendConnMu         sync.Mutex
	methodWhitelist       *StringSet
	readTimeout           time.Duration
	writeTimeout          time.Duration
	onClose               func()
	closeOnce             sync.Once
	requestHandler        func(*RPCReq) bool
	requestProcessor      func(context.Context, *RPCReq) *RPCRes
	requestSem            *semaphore.Weighted
	cancel                context.CancelFunc
	maxConcurrentRequests int64
	// isLimited is the connection's frontend rate limiter, applied to messages
	// relayed straight to the backend. Mapped RPCs are limited in requestProcessor.
	isLimited limiterFunc
	// maxBatchSize > 0 enables relaying batches of up to that many requests.
	maxBatchSize int
}

func NewWSProxier(backend *Backend, clientConn, backendConn *websocket.Conn, methodWhitelist *StringSet, onClose func()) *WSProxier {
	return &WSProxier{
		backend:               backend,
		clientConn:            clientConn,
		backendConn:           backendConn,
		methodWhitelist:       methodWhitelist,
		readTimeout:           defaultWSReadTimeout,
		writeTimeout:          defaultWSWriteTimeout,
		onClose:               onClose,
		maxConcurrentRequests: defaultMaxConcurrentWSRPCs,
	}
}

func (w *WSProxier) Proxy(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	w.cancel = cancel
	if w.maxConcurrentRequests > 0 {
		w.requestSem = semaphore.NewWeighted(w.maxConcurrentRequests)
	}
	errC := make(chan error, 2)
	go w.clientPump(ctx, errC)
	go w.backendPump(ctx, errC)
	err := <-errC
	w.close()
	return err
}

// metricMethodName bounds the method_name label cardinality for WS traffic by
// collapsing anything outside ws_method_whitelist to a sentinel.
//
// Both current call sites in clientPump are downstream of a successful
// prepareClientMsg, which already applies the same whitelist, so the collapsing
// branches are unreachable today and only the tests exercise them. This is kept
// deliberately: the bound is self-contained (it consults w.methodWhitelist
// directly, not the caller's gate), method names are client-supplied and
// reachable by unauthenticated clients, and unbounded Prometheus label
// cardinality is the failure mode. Any future WS metric site can call this
// without having to prove where it sits relative to the whitelist gate.
//
// Note this whitelist is not the one Server.metricMethodName uses: that one keys
// on rpc_method_mappings. shouldHandleWSRPC admits a request via
// txFilter.IsSubmissionMethod or txValidationMethods without consulting
// rpc_method_mappings, so a method in ws_method_whitelist but absent from
// rpc_method_mappings records under its real name when rejected by the semaphore
// here and as method_not_allowed when handleWSRPCInner rejects it. Both are
// rejections, so no call is miscounted, but sum by (method_name) is not
// comparable across the two paths in that (unusual) configuration.
func (w *WSProxier) metricMethodName(method string) string {
	if method == "" {
		return MethodUnknown
	}
	if !w.methodWhitelist.Has(method) {
		return MethodNotAllowed
	}
	return method
}

func (w *WSProxier) clientPump(ctx context.Context, errC chan error) {
	for {
		// Block until we get a message.
		msgType, msg, err := w.clientConn.ReadMessage()
		if err != nil {
			if err := w.writeBackendConn(websocket.CloseMessage, formatWSError(err)); err != nil {
				log.Error("error writing backendConn message", "err", err)
				errC <- err
				return
			}
			errC <- err
			return
		}

		// Stamp per-message arrival so the tx monitor's inclusion clock starts
		// when this request was read, not when the (long-lived) WS connection
		// opened. Overrides the connection-open time from populateContext.
		recvAt := time.Now()
		RecordWSMessage(ctx, w.backend.Name, SourceClient)

		// Route control messages to the backend. These don't
		// count towards the total RPC requests count.
		if msgType != websocket.TextMessage && msgType != websocket.BinaryMessage {
			err := w.writeBackendConn(msgType, msg)
			if err != nil {
				errC <- err
				return
			}
			continue
		}

		rpcRequestsTotal.Inc()

		if w.maxBatchSize > 0 && IsBatch(msg) {
			if err := w.relayClientBatch(ctx, msgType, msg); err != nil {
				errC <- err
				return
			}
			continue
		}

		// Don't bother sending invalid requests to the backend,
		// just handle them here.
		req, err := w.prepareClientMsg(msg)
		if err != nil {
			var id json.RawMessage
			// method is the raw client-supplied string and must only be logged,
			// never used as a metric label: it is unbounded, so labelling with it
			// lets a client create arbitrarily many series. It must also not be
			// passed to metricMethodName, or a client-supplied method such as
			// "unknown" could masquerade as the MethodUnknown sentinel and evade
			// the method_not_allowed bucket. metricLabel is derived from req
			// instead, since prepareClientMsg has exactly two failure modes:
			// req == nil means ParseRPCReq failed (no method to speak of);
			// req != nil means the method parsed but failed the whitelist check.
			method := MethodUnknown
			metricLabel := MethodUnknown
			if req != nil {
				id = req.ID
				method = req.Method
				metricLabel = MethodNotAllowed
			}
			log.Info(
				"error preparing client message",
				"auth", GetAuthCtx(ctx),
				"req_id", GetReqID(ctx),
				"method", method,
				"err", err,
			)
			// Build the response once and derive the metric from that same value, so
			// the recorded status cannot drift from what the client receives.
			errRes := NewRPCErrorRes(id, err)
			msg = mustMarshalJSON(errRes)
			RecordRPCError(ctx, BackendProxyd, metricLabel, err)
			RecordRPCCall(BackendProxyd, metricLabel, statusCodeForRPCRes(errRes), RPCRequestSourceWS)

			// Send error response to client
			err = w.writeClientConn(msgType, msg)
			if err != nil {
				errC <- err
				return
			}
			continue
		}

		// Send eth_accounts requests directly to the client
		if req.Method == "eth_accounts" {
			msg = mustMarshalJSON(NewRPCRes(req.ID, emptyArrayResponse))
			RecordRPCForward(ctx, BackendProxyd, "eth_accounts", RPCRequestSourceWS)
			RecordRPCCall(BackendProxyd, "eth_accounts", statusCodeOK, RPCRequestSourceWS)
			err = w.writeClientConn(msgType, msg)
			if err != nil {
				errC <- err
				return
			}
			continue
		}

		if w.requestHandler != nil && w.requestHandler(req) {
			if !w.acquireRequestSlot() {
				errRes := NewRPCErrorRes(req.ID, ErrTooManyRequests)
				msg = mustMarshalJSON(errRes)
				RecordRPCError(ctx, BackendProxyd, req.Method, ErrTooManyRequests)
				RecordRPCCall(BackendProxyd, w.metricMethodName(req.Method), statusCodeForRPCRes(errRes), RPCRequestSourceWS)
				err = w.writeClientConn(msgType, msg)
				if err != nil {
					errC <- err
					return
				}
				continue
			}
			// handleWSRPC records this call; do not record it here too.
			msgCtx := context.WithValue(ctx, ContextKeyReqReceivedAt, recvAt) // nolint:staticcheck
			go w.processClientRPC(msgCtx, msgType, req, errC)
			continue
		}

		if w.isLimited != nil && w.isLimited(req.Method) {
			log.Debug(
				"rate limited RPC",
				"source", RPCRequestSourceWS,
				"req_id", GetReqID(ctx),
				"method", req.Method,
				"auth", GetAuthCtx(ctx),
				"remote_ip", GetClientIP(ctx),
			)
			errRes := NewRPCErrorRes(req.ID, ErrOverRateLimit)
			RecordRPCError(ctx, BackendProxyd, req.Method, ErrOverRateLimit)
			RecordRPCCall(BackendProxyd, w.metricMethodName(req.Method), statusCodeForRPCRes(errRes), RPCRequestSourceWS)
			if err := w.writeClientConn(msgType, mustMarshalJSON(errRes)); err != nil {
				errC <- err
				return
			}
			continue
		}

		RecordRPCForward(ctx, w.backend.Name, req.Method, RPCRequestSourceWS)
		log.Info(
			"forwarded WS message to backend",
			"method", req.Method,
			"auth", GetAuthCtx(ctx),
			"req_id", GetReqID(ctx),
		)

		err = w.writeBackendConn(msgType, msg)
		if err != nil {
			errC <- err
			return
		}

		// Recorded after the write succeeds, so "relayed" means actually relayed —
		// a call lost to a failed backend write is not counted as one proxyd
		// delivered. Counted here rather than on the response because this call's
		// response returns asynchronously in backendPump with no id correlation back
		// to this request, so its outcome is unknowable on this side: counting at
		// send time guarantees usage completeness at the cost of an unknown status.
		RecordRPCCall(w.backend.Name, w.metricMethodName(req.Method), StatusCodeRelayed, RPCRequestSourceWS)
	}
}

func (w *WSProxier) acquireRequestSlot() bool {
	if w.requestSem == nil {
		return true
	}
	return w.requestSem.TryAcquire(1)
}

func (w *WSProxier) releaseRequestSlot() {
	if w.requestSem != nil {
		w.requestSem.Release(1)
	}
}

func (w *WSProxier) processClientRPC(ctx context.Context, msgType int, req *RPCReq, errC chan error) {
	defer w.releaseRequestSlot()
	defer func() {
		if r := recover(); r != nil {
			log.Error(
				"panic while processing WS RPC",
				"method", req.Method,
				"req_id", GetReqID(ctx),
				"panic", r,
				"stack", string(debug.Stack()),
			)
			_ = w.writeClientConn(msgType, mustMarshalJSON(NewRPCErrorRes(req.ID, ErrInternal)))
		}
	}()

	var res *RPCRes
	if w.requestProcessor == nil {
		res = NewRPCErrorRes(req.ID, ErrInternal)
	} else {
		res = w.requestProcessor(ctx, req)
	}
	if res == nil {
		res = NewRPCErrorRes(req.ID, ErrInternal)
	}
	if err := w.writeClientConn(msgType, mustMarshalJSON(res)); err != nil {
		log.Error(
			"error writing async WS RPC response",
			"method", req.Method,
			"auth", GetAuthCtx(ctx),
			"req_id", GetReqID(ctx),
			"err", err,
		)
		select {
		case errC <- err:
		default:
		}
	}
}

func (w *WSProxier) backendPump(ctx context.Context, errC chan error) {
	for {
		// Block until we get a message.
		msgType, msg, err := w.backendConn.ReadMessage()
		if err != nil {
			if err := w.writeClientConn(websocket.CloseMessage, formatWSError(err)); err != nil {
				log.Error("error writing clientConn message", "err", err)
				errC <- err
				return
			}
			errC <- err
			return
		}

		RecordWSMessage(ctx, w.backend.Name, SourceBackend)

		// Route control messages directly to the client.
		if msgType != websocket.TextMessage && msgType != websocket.BinaryMessage {
			err := w.writeClientConn(msgType, msg)
			if err != nil {
				errC <- err
				return
			}
			continue
		}

		// Batch replies are relayed as-is. The backend only gets batches when
		// they are enabled, so otherwise an array is a bad response.
		if w.maxBatchSize > 0 && IsBatch(msg) {
			var batchRes []*RPCRes
			if err := json.Unmarshal(msg, &batchRes); err != nil {
				log.Info("backend responded with invalid batch", "source", "ws", "err", err, "req_id", GetReqID(ctx))
				msg = mustMarshalJSON(NewRPCErrorRes(nil, ErrBackendBadResponse))
			}
			for _, res := range batchRes {
				if res != nil && res.IsError() {
					log.Info(
						"backend responded with RPC error",
						"code", res.Error.Code,
						"msg", res.Error.Message,
						"source", "ws",
						"auth", GetAuthCtx(ctx),
						"req_id", GetReqID(ctx),
					)
					RecordRPCError(ctx, w.backend.Name, MethodUnknown, res.Error)
				}
			}
			if err := w.writeClientConn(msgType, msg); err != nil {
				errC <- err
				return
			}
			continue
		}

		res, err := w.parseBackendMsg(msg)
		isNotification := false
		if err != nil {
			var id json.RawMessage
			if res != nil {
				id = res.ID
			}
			msg = mustMarshalJSON(NewRPCErrorRes(id, err))
			log.Info("backend responded with error", "err", err)
		} else {
			// A backend message with no id and no error is a subscription notification
			// pushed by the backend, not a response to a client call. A message WITH an
			// id is a response to a relayed call, already counted at send time in
			// clientPump — counting it here would double-count. parseBackendMsg does no
			// shape validation beyond JSON parsing, so an id-less *error* frame is also
			// possible and is not a notification either.
			isNotification = len(res.ID) == 0 && !res.IsError()
			if res.IsError() {
				log.Info(
					"backend responded with RPC error",
					"code", res.Error.Code,
					"msg", res.Error.Message,
					"source", "ws",
					"auth", GetAuthCtx(ctx),
					"req_id", GetReqID(ctx),
				)
				RecordRPCError(ctx, w.backend.Name, MethodUnknown, res.Error)
			} else {
				log.Info(
					"forwarded WS message to client",
					"auth", GetAuthCtx(ctx),
					"req_id", GetReqID(ctx),
				)
			}
		}

		err = w.writeClientConn(msgType, msg)
		if err != nil {
			errC <- err
			return
		}

		// Recorded only after the client write succeeds: the metric claims delivery,
		// so a notification dropped on a slow or disconnected client must not read as
		// one the subscriber received.
		if isNotification {
			RecordRPCNotification(w.backend.Name)
		}
	}
}

func (w *WSProxier) close() {
	w.closeOnce.Do(func() {
		if w.cancel != nil {
			w.cancel()
		}
		w.clientConn.Close()
		w.backendConn.Close()
		activeBackendWsConnsGauge.WithLabelValues(w.backend.Name).Dec()
		if w.onClose != nil {
			w.onClose()
		}
	})
}

// relayClientBatch forwards a batch unchanged when every element can be relayed
// and is within the rate limit. Otherwise nothing is forwarded and the client
// gets an error for every element. As on HTTP, only valid, relayable elements
// count toward the rate limit, and only once the whole batch is valid.
func (w *WSProxier) relayClientBatch(ctx context.Context, msgType int, msg []byte) error {
	raws, err := ParseBatchRPCReq(msg)
	if err != nil {
		RecordRPCError(ctx, BackendProxyd, MethodUnknown, err)
		return w.writeClientConn(msgType, mustMarshalJSON(NewRPCErrorRes(nil, ErrParseErr)))
	}
	RecordBatchSize(len(raws))
	if len(raws) == 0 {
		return w.writeClientConn(msgType, mustMarshalJSON(NewRPCErrorRes(nil, ErrInvalidRequest("must specify at least one batch call"))))
	}
	if len(raws) > w.maxBatchSize {
		RecordRPCError(ctx, BackendProxyd, MethodUnknown, ErrTooManyBatchRequests)
		return w.writeClientConn(msgType, mustMarshalJSON(NewRPCErrorRes(nil, ErrTooManyBatchRequests)))
	}

	reqs := make([]*RPCReq, len(raws))
	errs := make([]error, len(raws))
	rejected := false
	for i, raw := range raws {
		req, err := w.prepareClientMsg(raw)
		if err == nil && (req.Method == "eth_accounts" || (w.requestHandler != nil && w.requestHandler(req))) {
			// Methods proxyd answers itself (eth_accounts, mapped, tx submission)
			// cannot be relayed inside a batch.
			err = ErrInvalidRequest("method cannot be batched over websocket")
		}
		reqs[i], errs[i] = req, err
		rejected = rejected || err != nil
	}
	if !rejected && w.isLimited != nil {
		for i, req := range reqs {
			if w.isLimited(req.Method) {
				errs[i] = ErrOverRateLimit
				rejected = true
			}
		}
	}

	if rejected {
		res := make([]*RPCRes, len(raws))
		for i, req := range reqs {
			var id json.RawMessage
			method := MethodUnknown
			if req != nil {
				id = req.ID
				method = req.Method
			}
			err := errs[i]
			if err == nil {
				err = ErrWSBatchRejected
			} else {
				RecordRPCError(ctx, BackendProxyd, method, err)
			}
			res[i] = NewRPCErrorRes(id, err)
			RecordRPCCall(BackendProxyd, w.metricMethodName(method), statusCodeForRPCRes(res[i]), RPCRequestSourceWS)
		}
		log.Info(
			"rejected WS batch",
			"size", len(raws),
			"auth", GetAuthCtx(ctx),
			"req_id", GetReqID(ctx),
		)
		return w.writeClientConn(msgType, mustMarshalJSON(res))
	}

	if err := w.writeBackendConn(msgType, msg); err != nil {
		return err
	}
	for _, req := range reqs {
		RecordRPCForward(ctx, w.backend.Name, req.Method, RPCRequestSourceWS)
		RecordRPCCall(w.backend.Name, w.metricMethodName(req.Method), StatusCodeRelayed, RPCRequestSourceWS)
	}
	log.Info(
		"forwarded WS batch to backend",
		"size", len(reqs),
		"auth", GetAuthCtx(ctx),
		"req_id", GetReqID(ctx),
	)
	return nil
}

func (w *WSProxier) prepareClientMsg(msg []byte) (*RPCReq, error) {
	req, err := ParseRPCReq(msg)
	if err != nil {
		return nil, err
	}

	if err := ValidateRPCReq(req); err != nil {
		return nil, err
	}

	if !w.methodWhitelist.Has(req.Method) {
		return req, ErrMethodNotWhitelisted
	}

	return req, nil
}

func (w *WSProxier) parseBackendMsg(msg []byte) (*RPCRes, error) {
	res, err := ParseRPCRes(bytes.NewReader(msg))
	if err != nil {
		log.Warn("error parsing RPC response", "source", "ws", "err", err)
		return res, ErrBackendBadResponse
	}
	return res, nil
}

func (w *WSProxier) writeClientConn(msgType int, msg []byte) error {
	w.clientConnMu.Lock()
	defer w.clientConnMu.Unlock()
	if err := w.clientConn.SetWriteDeadline(time.Now().Add(w.writeTimeout)); err != nil {
		log.Error("ws client write timeout", "err", err)
		return err
	}
	err := w.clientConn.WriteMessage(msgType, msg)
	return err
}

func (w *WSProxier) writeBackendConn(msgType int, msg []byte) error {
	w.backendConnMu.Lock()
	defer w.backendConnMu.Unlock()
	if err := w.backendConn.SetWriteDeadline(time.Now().Add(w.writeTimeout)); err != nil {
		log.Error("ws backend write timeout", "err", err)
		return err
	}
	err := w.backendConn.WriteMessage(msgType, msg)
	return err
}

func mustMarshalJSON(in interface{}) []byte {
	out, err := json.Marshal(in)
	if err != nil {
		panic(err)
	}
	return out
}

func formatWSError(err error) []byte {
	m := websocket.FormatCloseMessage(websocket.CloseNormalClosure, fmt.Sprintf("%v", err))
	if e, ok := err.(*websocket.CloseError); ok {
		if e.Code != websocket.CloseNoStatusReceived {
			m = websocket.FormatCloseMessage(e.Code, e.Text)
		}
	}
	return m
}

func sleepContext(ctx context.Context, duration time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(duration):
	}
}

type LimitedHTTPClient struct {
	http.Client
	sem         *semaphore.Weighted
	backendName string
}

func (c *LimitedHTTPClient) DoLimited(req *http.Request) (*http.Response, error) {
	if c.sem == nil {
		return c.Do(req)
	}

	if err := c.sem.Acquire(req.Context(), 1); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, ErrContextCanceled
		}
		tooManyRequestErrorsTotal.WithLabelValues(c.backendName).Inc()
		// Wrap the sentinel too, so doForward keeps this local admission
		// failure out of the backend's error rate.
		return nil, fmt.Errorf("%w %w", ErrTooManyRequests, err)
	}
	defer c.sem.Release(1)
	return c.Do(req)
}

func RecordBatchRPCError(ctx context.Context, backendName string, reqs []*RPCReq, err error) {
	for _, req := range reqs {
		RecordRPCError(ctx, backendName, req.Method, err)
	}
}

func MaybeRecordErrorsInRPCRes(ctx context.Context, backendName string, reqs []*RPCReq, resBatch []*RPCRes) {
	log.Debug("forwarded RPC request",
		"backend", backendName,
		"auth", GetAuthCtx(ctx),
		"req_id", GetReqID(ctx),
		"batch_size", len(reqs),
	)

	var lastError *RPCErr
	for i, res := range resBatch {
		if res.IsError() {
			lastError = res.Error
			RecordRPCError(ctx, backendName, reqs[i].Method, res.Error)
		}
	}

	if lastError != nil {
		log.Info(
			"backend responded with RPC error",
			"backend", backendName,
			"last_error_code", lastError.Code,
			"last_error_msg", lastError.Message,
			"req_id", GetReqID(ctx),
			"source", "rpc",
			"auth", GetAuthCtx(ctx),
		)
	}
}

func RecordBatchRPCForward(ctx context.Context, backendName string, reqs []*RPCReq, source string) {
	for _, req := range reqs {
		RecordRPCForward(ctx, backendName, req.Method, source)
	}
}

func (b *Backend) ClearSlidingWindows() {
	b.intermittentErrorsSlidingWindow.Clear()
	b.networkRequestsSlidingWindow.Clear()
}

func stripXFF(xff string) string {
	ipList := strings.Split(xff, ",")
	return strings.TrimSpace(ipList[0])
}

type BackendGroupRPCResponse struct {
	RPCRes   []*RPCRes
	ServedBy string
	error    error
}

func (bg *BackendGroup) ForwardRequestToBackendGroup(
	rpcReqs []*RPCReq,
	backends []*Backend,
	ctx context.Context,
	isBatch bool,
	source string,
) *BackendGroupRPCResponse {
	for _, back := range backends {
		res := make([]*RPCRes, 0)
		var err error

		servedBy := fmt.Sprintf("%s/%s", bg.Name, back.Name)

		if len(rpcReqs) > 0 {

			res, err = back.ForwardWithSource(ctx, rpcReqs, isBatch, source)

			// below are errors that we explicitly handle so that we don't
			// mark this request as unserviceable (unserviceable requests
			// indicate a problem with our backends, but there is nothing
			// wrong with our backends for these errors)
			if errors.Is(err, ErrConsensusGetReceiptsCantBeBatched) ||
				errors.Is(err, ErrConsensusGetReceiptsInvalidTarget) ||
				// context canceled happens when either the client cancels the request
				// or proxyd cancels the request. Proxyd only cancels requests when
				// the server is shutting down, so this must be the client cancelling
				// the request.
				// We catch this error here so that we don't mark this request as
				// unserviceable
				errors.Is(err, ErrContextCanceled) {
				return &BackendGroupRPCResponse{
					RPCRes:   nil,
					ServedBy: "",
					error:    err,
				}
			}

			if errors.Is(err, ErrBackendResponseTooLarge) ||
				// we check for "request body too large" when first serving a request,
				// so this is a special case where the backend has its own rules around
				// request body size and returns a 413 error. We've seen this with quicknode
				errors.Is(err, ErrRequestBodyTooLarge) ||
				errors.Is(err, ErrMethodNotWhitelisted) {
				return &BackendGroupRPCResponse{
					RPCRes:   nil,
					ServedBy: servedBy,
					error:    err,
				}
			}

			// below are errors that do indicate a problem with our backends
			// and if these errors are encountered for all backends, we will
			// mark this request as unserviceable
			if errors.Is(err, ErrBackendOffline) {
				log.Warn(
					"skipping offline backend",
					"name", back.Name,
					"auth", GetAuthCtx(ctx),
					"req_id", GetReqID(ctx),
				)
				continue
			}
			if errors.Is(err, ErrBackendOverCapacity) {
				log.Warn(
					"skipping over-capacity backend",
					"name", back.Name,
					"auth", GetAuthCtx(ctx),
					"req_id", GetReqID(ctx),
				)
				continue
			}
			if err != nil {
				log.Error(
					"error forwarding request to backend",
					"name", back.Name,
					"req_id", GetReqID(ctx),
					"auth", GetAuthCtx(ctx),
					"err", err,
				)
				continue
			}
		}

		return &BackendGroupRPCResponse{
			RPCRes:   res,
			ServedBy: servedBy,
			error:    nil,
		}
	}

	return &BackendGroupRPCResponse{
		RPCRes:   nil,
		ServedBy: "",
		error:    ErrNoBackends,
	}

}

func OverrideResponses(res []*RPCRes, overriddenResponses []*indexedReqRes) []*RPCRes {
	for _, ov := range overriddenResponses {
		// proxyd produced this response itself; no backend saw the request. Mark it
		// so per-call metrics do not attribute it to whichever backend served the
		// elements that were forwarded alongside it.
		ov.res.servedLocally = true
		if len(res) > 0 {
			// insert ov.res at position ov.index
			res = append(res[:ov.index], append([]*RPCRes{ov.res}, res[ov.index:]...)...)
		} else {
			res = append(res, ov.res)
		}
	}
	return res
}

func (bg *BackendGroup) OverwriteConsensusResponses(rpcReqs []*RPCReq, overriddenResponses []*indexedReqRes, rewrittenReqs []*RPCReq) ([]*RPCReq, []*indexedReqRes) {
	rctx := RewriteContext{
		latest:         bg.Consensus.GetLatestBlockNumber(),
		safe:           bg.Consensus.GetSafeBlockNumber(),
		finalized:      bg.Consensus.GetFinalizedBlockNumber(),
		maxBlockRange:  bg.Consensus.maxBlockRange,
		consensusMode:  true,
		consensusLayer: bg.Consensus.IsConsensusLayer(),
	}

	for i, req := range rpcReqs {
		// CL mode: serve optimism_syncStatus directly from the pin-backend cache.
		// The cache holds the full response from the backend with the lowest current_l1,
		// ensuring all fields are internally consistent (single-backend snapshot).
		if rctx.consensusLayer && req.Method == "optimism_syncStatus" {
			body := bg.Consensus.GetConsensusSyncStatusBody()
			var res RPCRes
			if body != nil {
				RecordCLSyncStatusCacheHit(bg)
				res = RPCRes{JSONRPC: JSONRPCVersion, ID: req.ID, Result: body}
			} else {
				// Cache not yet populated (first consensus cycle not complete).
				// Return an error rather than forwarding to an arbitrary backend,
				// which would bypass consensus guarantees.
				RecordCLSyncStatusCacheMiss(bg)
				res = RPCRes{JSONRPC: JSONRPCVersion, ID: req.ID, Error: ErrCLConsensusSyncNotReady}
			}
			overriddenResponses = append(overriddenResponses, &indexedReqRes{
				index: i,
				req:   req,
				res:   &res,
			})
			continue
		}

		res := RPCRes{JSONRPC: JSONRPCVersion, ID: req.ID}
		result, err := RewriteTags(rctx, req, &res)
		switch result {
		case RewriteOverrideError:
			overriddenResponses = append(overriddenResponses, &indexedReqRes{
				index: i,
				req:   req,
				res:   &res,
			})
			if errors.Is(err, ErrRewriteBlockOutOfRange) {
				// Return spec-compliant response for out-of-range blocks
				// instead of forwarding to backend (fail-fast)
				log.Debug(
					"returning spec-compliant response for out-of-range block request",
					"method", req.Method,
					"req_id", req.ID,
				)
				switch req.Method {
				case "eth_getBlockByNumber",
					"eth_getBlockByHash",
					"eth_getBlockReceipts",
					"eth_getBlockTransactionCountByNumber",
					"eth_getUncleCountByBlockNumber",
					"eth_getTransactionByBlockNumberAndIndex",
					"eth_getUncleByBlockNumberAndIndex",
					"debug_getRawReceipts",
					"consensus_getReceipts":
					res.Result = json.RawMessage("null")
				case "eth_getLogs",
					"eth_newFilter":
					res.Error = ErrBlockRangeBeyondHead
				default:
					res.Error = ErrBlockNotFound
				}
			} else if errors.Is(err, ErrRewriteRangeTooLarge) {
				res.Error = ErrInvalidParams(
					fmt.Sprintf("block range greater than %d max", rctx.maxBlockRange),
				)
			} else if errors.Is(err, ErrRewriteMissingParams) {
				res.Error = ErrInvalidParams(err.Error())
			} else {
				res.Error = ErrParseErr
			}
		case RewriteOverrideResponse:
			overriddenResponses = append(overriddenResponses, &indexedReqRes{
				index: i,
				req:   req,
				res:   &res,
			})
		case RewriteOverrideRequest, RewriteNone:
			rewrittenReqs = append(rewrittenReqs, req)
		}
	}
	return rewrittenReqs, overriddenResponses
}

func (bg *BackendGroup) OverwriteNonConsensusRequests(rpcReqs []*RPCReq, overriddenResponses []*indexedReqRes) ([]*RPCReq, []*indexedReqRes) {
	rctx := RewriteContext{
		latest:        0,
		safe:          0,
		finalized:     0,
		maxBlockRange: bg.maxBlockRange,
		consensusMode: false,
	}

	rewrittenReqs := make([]*RPCReq, 0, len(rpcReqs))

	for i, req := range rpcReqs {
		res := RPCRes{JSONRPC: JSONRPCVersion, ID: req.ID}
		result, err := RewriteTags(rctx, req, &res)
		switch result {
		case RewriteOverrideError:
			overriddenResponses = append(overriddenResponses, &indexedReqRes{
				index: i,
				req:   req,
				res:   &res,
			})
			if errors.Is(err, ErrRewriteRangeTooLarge) {
				res.Error = ErrInvalidParams(
					fmt.Sprintf("block range greater than %d max", rctx.maxBlockRange),
				)
			} else {
				res.Error = ErrInvalidParams(err.Error())
			}
		case RewriteOverrideResponse:
			overriddenResponses = append(overriddenResponses, &indexedReqRes{
				index: i,
				req:   req,
				res:   &res,
			})
		case RewriteOverrideRequest, RewriteNone:
			rewrittenReqs = append(rewrittenReqs, req)
		}
	}
	return rewrittenReqs, overriddenResponses
}
