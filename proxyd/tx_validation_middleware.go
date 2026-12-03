package proxyd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	maxBundleTransactions            = 100
	defaultValidationTimeoutSeconds  = 5
	defaultValidationMaxIdleConns    = 10
	defaultValidationIdleConnTimeout = 30 * time.Second
	defaultValidationMaxConnsPerHost = 10
	maxValidationErrorBodyLogLen     = 256
)

// TxValidationFunc validates a batch of transactions and returns a map of tx hashes to unauthorized status.
// The endpoint is the middleware service URL, and payload is the request body to send.
type TxValidationFunc func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error)

// TransactionWithFrom represents a transaction with the sender address included.
// We use a map instead of types.Transaction because go-ethereum's Transaction type
// does not include the "from" field in its JSON marshaling - the sender address must
// be derived from the signature using ecrecover. This type allows us to include
// "from" at the same level as other transaction fields for the validation service.
type TransactionWithFrom map[string]interface{}

// TxValidationMiddlewareConfig configures the transaction validation middleware.
type TxValidationMiddlewareConfig struct {
	// Enabled determines whether the middleware is active
	Enabled bool `toml:"enabled"`

	// Endpoint is the URL of the validation middleware service
	Endpoint string `toml:"endpoint"`

	// Methods is the list of RPC methods to apply validation to.
	// Defaults to ["eth_sendRawTransaction", "eth_sendRawTransactionConditional", "eth_sendBundle"] if not specified.
	Methods []string `toml:"methods"`

	// APIKey is an optional credential sent to the validation service in the
	// x-api-key header. No header is sent when empty. Supports $ENV_VAR
	// indirection like other secrets in the config.
	APIKey string `toml:"api_key"`

	// TimeoutSeconds is the timeout for validation HTTP requests. Defaults to 5 seconds.
	TimeoutSeconds int `toml:"timeout_seconds"`

	// MaxConnsPerHost caps concurrent connections to the validation service.
	// Over plain HTTP/1.1 this is also the cap on in-flight validations; further
	// requests queue for a free connection, and that wait counts against
	// TimeoutSeconds. Defaults to 10.
	MaxConnsPerHost int `toml:"max_conns_per_host"`

	// MaxIdleConns is the number of idle connections kept open to the validation
	// service between bursts. Defaults to 10.
	MaxIdleConns int `toml:"max_idle_conns"`

	// FailOpen determines whether transactions should be allowed through if the validation
	// service returns an error. Defaults to true for safety (fail-open).
	FailOpen *bool `toml:"fail_open"`

	// AllowMissingVerdicts lets a request pass when the validation response has
	// no verdict for one of its transactions. Defaults to false, which rejects
	// such a request. It is independent of FailOpen, which only applies when the
	// validation service fails.
	AllowMissingVerdicts bool `toml:"allow_missing_verdicts"`
}

// TxValidationClient is a reusable HTTP client for validation requests.
type TxValidationClient struct {
	client  *http.Client
	timeout time.Duration
	apiKey  string
}

// NewTxValidationClient creates a new validation client from the middleware
// config. Unset (zero or negative) numeric fields fall back to defaults.
// cfg.APIKey is optional: when non-empty it is sent on every request in the
// x-api-key header.
func NewTxValidationClient(cfg TxValidationMiddlewareConfig) *TxValidationClient {
	timeoutSeconds := cfg.TimeoutSeconds
	if timeoutSeconds <= 0 {
		timeoutSeconds = defaultValidationTimeoutSeconds
	}
	maxConnsPerHost := cfg.MaxConnsPerHost
	if maxConnsPerHost <= 0 {
		maxConnsPerHost = defaultValidationMaxConnsPerHost
	}
	maxIdleConns := cfg.MaxIdleConns
	if maxIdleConns <= 0 {
		maxIdleConns = defaultValidationMaxIdleConns
	}
	return &TxValidationClient{
		client: &http.Client{
			Transport: &http.Transport{
				MaxConnsPerHost: maxConnsPerHost,
				MaxIdleConns:    maxIdleConns,
				// All traffic goes to a single host; without this Go keeps only 2
				// idle conns per host and churns the rest after every burst.
				MaxIdleConnsPerHost: maxIdleConns,
				IdleConnTimeout:     defaultValidationIdleConnTimeout,
			},
		},
		timeout: time.Duration(timeoutSeconds) * time.Second,
		apiKey:  cfg.APIKey,
	}
}

// Validate performs the HTTP request to the validation middleware service.
// Returns a map of tx hashes to unauthorized status.
func (c *TxValidationClient) Validate(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
	// Detach from the request context so that client disconnects don't cancel
	// the middleware request, allowing transactions to bypass validation when failing open.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.timeout)
	defer cancel()

	ctx = httptrace.WithClientTrace(ctx, connTimingTrace(GetReqID(ctx)))

	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewBuffer(payload))
	if err != nil {
		return nil, fmt.Errorf("failed to create validation request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("x-api-key", c.apiKey)
	}

	start := time.Now()
	defer func() { txValidationDurationSeconds.Observe(time.Since(start).Seconds()) }()

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute validation request: %w", err)
	}
	defer resp.Body.Close()
	txValidationHTTPResponsesTotal.WithLabelValues(strconv.Itoa(resp.StatusCode)).Inc()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read validation response body: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("validation service returned HTTP %d: %s", resp.StatusCode, truncate(string(body), maxValidationErrorBodyLogLen))
	}

	var validationRes txValidationResponse
	if err := json.Unmarshal(body, &validationRes); err != nil {
		return nil, fmt.Errorf("failed to unmarshal validation response: %w", err)
	}

	if msg := validationRes.ErrorCode + validationRes.ErrorMessage; msg != "" {
		log.Error("tx validation service error", "req_id", GetReqID(ctx), "error", msg)
		return nil, ErrInternal
	}
	if validationRes.Unauthorized == nil {
		return nil, fmt.Errorf("validation response missing unauthorized field: %s", truncate(string(body), maxValidationErrorBodyLogLen))
	}
	return validationRes.Unauthorized, nil
}

// connTimingTrace logs when a validation request starts waiting for a pooled
// connection and when it gets one. conn_queued_ms includes any dial time.
// Hooks may fire from other goroutines.
func connTimingTrace(reqID string) *httptrace.ClientTrace {
	var mu sync.Mutex
	var connQueued time.Time
	return &httptrace.ClientTrace{
		GetConn: func(string) {
			mu.Lock()
			connQueued = time.Now()
			mu.Unlock()
			log.Info("tx validation conn queued", "req_id", reqID)
		},
		GotConn: func(httptrace.GotConnInfo) {
			mu.Lock()
			queued := time.Since(connQueued)
			mu.Unlock()
			log.Info("tx validation got conn", "req_id", reqID, "conn_queued_ms", queued.Milliseconds())
		},
	}
}

// txValidationResponse represents the response from the validation middleware.
type txValidationResponse struct {
	Unauthorized map[string]bool `json:"unauthorized"`
	ErrorCode    string          `json:"errorCode"`
	ErrorMessage string          `json:"errorMessage"`
}

// txValidationRequest is the request payload sent to the validation service.
type txValidationRequest struct {
	Txs map[string]TransactionWithFrom `json:"txs"`
}

// buildValidationPayload builds a batch request payload with txs mapped by hash.
func buildValidationPayload(txsWithSenders map[string]TransactionWithFrom) ([]byte, error) {
	req := txValidationRequest{
		Txs: txsWithSenders,
	}
	return json.Marshal(req)
}

type TxValidationMethodSet map[string]struct{}

func (s TxValidationMethodSet) Contains(method string) bool {
	_, ok := s[method]
	return ok
}

func NewTxValidationMethodSet(methods []string) TxValidationMethodSet {
	set := make(TxValidationMethodSet, len(methods))
	for _, m := range methods {
		set[m] = struct{}{}
	}
	return set
}

var DefaultTxValidationMethods = []string{
	"eth_sendRawTransaction",
	"eth_sendRawTransactionConditional",
	"eth_sendBundle",
}

func defaultTxValidationMethods() TxValidationMethodSet {
	return NewTxValidationMethodSet(DefaultTxValidationMethods)
}

func (m *txMiddlewareModule) validate(ctx context.Context, method string, txs []*types.Transaction) error {
	if len(txs) > maxBundleTransactions {
		log.Warn("bundle contains too many transactions",
			"req_id", GetReqID(ctx),
			"method", method,
			"tx_count", len(txs),
			"max_allowed", maxBundleTransactions)
		txValidationResultsTotal.WithLabelValues(method, "invalid").Inc()
		return ErrInvalidParams(fmt.Sprintf("bundle contains %d transactions, maximum allowed is %d", len(txs), maxBundleTransactions))
	}

	txsWithSenders, err := buildTxsWithSenders(ctx, txs)
	if err != nil {
		txValidationResultsTotal.WithLabelValues(method, "invalid").Inc()
		return err
	}

	payload, err := buildValidationPayload(txsWithSenders)
	if err != nil {
		log.Error("error building validation payload", "err", err, "req_id", GetReqID(ctx))
		txValidationResultsTotal.WithLabelValues(method, "internal_error").Inc()
		return ErrInternal
	}

	log.Debug("validating transactions with middleware",
		"req_id", GetReqID(ctx),
		"method", method,
		"tx_count", len(txs),
		"endpoint", m.endpoint,
	)

	start := time.Now()
	validationResults, validationErr := m.fn(ctx, m.endpoint, payload)
	duration := time.Since(start)
	if validationErr != nil {
		if m.failOpen {
			log.Warn("tx validation service error, allowing transactions through (fail_open=true)",
				"req_id", GetReqID(ctx),
				"method", method,
				"error", validationErr,
				"tx_count", len(txs),
				"duration", duration,
			)
			txValidationResultsTotal.WithLabelValues(method, "error_fail_open").Inc()
			return nil
		}
		log.Warn("tx validation service error, rejecting transactions (fail_open=false)",
			"req_id", GetReqID(ctx),
			"method", method,
			"error", validationErr,
			"tx_count", len(txs),
			"duration", duration,
		)
		txValidationResultsTotal.WithLabelValues(method, "error_fail_closed").Inc()
		return ErrTransactionRejected // the fail_closed behaviour is about rejecting the transaction
	}

	verdicts := normalizeVerdicts(validationResults)
	for txHash, isUnauthorized := range verdicts {
		if isUnauthorized {
			txData := txsWithSenders[txHash]
			log.Info("transaction rejected by validation middleware",
				"req_id", GetReqID(ctx),
				"method", method,
				"from", txData["from"],
				"tx_hash", txHash,
				"tx_count", len(txs),
				"duration", duration,
			)
			txValidationResultsTotal.WithLabelValues(method, "rejected").Inc()
			return ErrTransactionRejected
		}
	}

	// The validation service leaves out of its response any transaction it
	// could not parse, so a missing verdict means that transaction was never
	// screened. It is rejected unless allow_missing_verdicts is set, whatever
	// fail_open says.
	if missing := missingVerdicts(txsWithSenders, verdicts); len(missing) > 0 {
		if m.allowMissingVerdicts {
			log.Debug("tx validation response missing verdicts, allowing transactions through (allow_missing_verdicts=true)",
				"req_id", GetReqID(ctx),
				"method", method,
				"missing_tx_hashes", strings.Join(missing, ","),
				"missing_count", len(missing),
				"tx_count", len(txs),
				"duration", duration,
			)
			txValidationResultsTotal.WithLabelValues(method, "missing_verdict_allowed").Inc()
			return nil
		}
		log.Warn("tx validation response missing verdicts, rejecting transactions",
			"req_id", GetReqID(ctx),
			"method", method,
			"missing_tx_hashes", strings.Join(missing, ","),
			"missing_count", len(missing),
			"tx_count", len(txs),
			"duration", duration,
		)
		txValidationResultsTotal.WithLabelValues(method, "missing_verdict_rejected").Inc()
		return ErrTransactionRejected
	}

	log.Info("transactions passed validation middleware",
		"req_id", GetReqID(ctx),
		"method", method,
		"tx_count", len(txs),
		"duration", duration,
	)
	txValidationResultsTotal.WithLabelValues(method, "passed").Inc()
	return nil
}

// normalizeVerdicts lowercases the tx hashes in a validation response so they
// match the lowercase keys built by buildTxsWithSenders.
// If two hashes collide after lowercasing, an unauthorized verdict wins.
func normalizeVerdicts(verdicts map[string]bool) map[string]bool {
	normalized := make(map[string]bool, len(verdicts))
	for txHash, isUnauthorized := range verdicts {
		key := strings.ToLower(txHash)
		normalized[key] = normalized[key] || isUnauthorized
	}
	return normalized
}

// missingVerdicts returns the sorted hashes of the transactions that have no
// verdict in the normalized validation response.
func missingVerdicts(txs map[string]TransactionWithFrom, verdicts map[string]bool) []string {
	var missing []string
	for txHash := range txs {
		if _, ok := verdicts[txHash]; !ok {
			missing = append(missing, txHash)
		}
	}
	sort.Strings(missing)
	return missing
}

// buildTxsWithSenders builds a map of tx hashes to TransactionWithFrom objects.
func buildTxsWithSenders(ctx context.Context, txs []*types.Transaction) (map[string]TransactionWithFrom, error) {
	result := make(map[string]TransactionWithFrom, len(txs))
	for _, tx := range txs {
		from, err := getSender(tx)
		if err != nil {
			log.Debug("could not get sender from transaction for validation", "err", err, "req_id", GetReqID(ctx))
			return nil, ErrInvalidParams(err.Error())
		}

		// Marshal txn to JSON, then unmarshal to map to get all fields
		txJSON, err := tx.MarshalJSON()
		if err != nil {
			log.Debug("could not marshal transaction for validation", "err", err, "req_id", GetReqID(ctx))
			return nil, ErrInternal
		}

		var txMap map[string]interface{}
		if err := json.Unmarshal(txJSON, &txMap); err != nil {
			log.Debug("could not unmarshal transaction for validation", "err", err, "req_id", GetReqID(ctx))
			return nil, ErrInternal
		}

		// Add "from" at the same level as other tx fields.
		// This is necessary because types.Transaction.MarshalJSON() does not include
		// the sender address - it must be derived via ecrecover from the signature.
		txMap["from"] = from.Hex()
		// Keys must be lowercase to match the output of normalizeVerdicts.
		result[strings.ToLower(tx.Hash().Hex())] = txMap
	}
	return result, nil
}

// getSender derives the sender address from a signed transaction.
func getSender(tx *types.Transaction) (common.Address, error) {
	var signer types.Signer
	if tx.ChainId().Sign() == 0 {
		signer = new(types.HomesteadSigner)
	} else {
		signer = types.LatestSignerForChainID(tx.ChainId())
	}
	return types.Sender(signer, tx)
}

func transactionsFromBundleReq(ctx context.Context, req *RPCReq) ([]*types.Transaction, error) {
	var params []json.RawMessage
	if err := json.Unmarshal(req.Params, &params); err != nil {
		log.Debug("error unmarshalling bundle params", "err", err, "req_id", GetReqID(ctx))
		return nil, ErrParseErr
	}
	if len(params) < 1 {
		log.Debug("bundle request missing params", "req_id", GetReqID(ctx))
		return nil, ErrInvalidParams("missing bundle params")
	}
	var bundle struct {
		Txs []string `json:"txs"`
	}
	if err := json.Unmarshal(params[0], &bundle); err != nil {
		log.Debug("error unmarshalling bundle object", "err", err, "req_id", GetReqID(ctx))
		return nil, ErrInvalidParams(err.Error())
	}
	if len(bundle.Txs) == 0 {
		log.Debug("bundle has no txs", "req_id", GetReqID(ctx))
		return nil, ErrInvalidParams("bundle has no txs")
	}
	txs := make([]*types.Transaction, 0, len(bundle.Txs))
	for i, txHex := range bundle.Txs {
		tx, err := decodeSignedTx(ctx, txHex)
		if err != nil {
			log.Debug("failed to decode tx in bundle", "index", i, "err", err, "req_id", GetReqID(ctx))
			return nil, err
		}
		txs = append(txs, tx)
	}
	return txs, nil
}

func decodeSignedTx(ctx context.Context, txHex string) (*types.Transaction, error) {
	var data hexutil.Bytes
	if err := data.UnmarshalText([]byte(txHex)); err != nil {
		log.Debug("error decoding raw tx data", "err", err, "req_id", GetReqID(ctx))
		return nil, ErrInvalidParams(err.Error())
	}

	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(data); err != nil {
		log.Debug("could not unmarshal transaction", "err", err, "req_id", GetReqID(ctx))
		return nil, ErrInvalidParams(err.Error())
	}
	return tx, nil
}
