package proxyd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestBuildValidationPayload(t *testing.T) {
	tx := createSignedTestTransaction(t)
	txHash := tx.Hash().Hex()

	from, err := getSender(tx)
	require.NoError(t, err)

	txsWithSenders, err := buildTxsWithSenders(context.Background(), []*types.Transaction{tx})
	require.NoError(t, err)

	payload, err := buildValidationPayload(txsWithSenders)
	require.NoError(t, err)

	var result struct {
		Txs map[string]TransactionWithFrom `json:"txs"`
	}
	err = json.Unmarshal(payload, &result)
	require.NoError(t, err)

	// Verify the "txs" wrapper exists and contains the tx hash
	require.NotNil(t, result.Txs)
	txData, ok := result.Txs[txHash]
	require.True(t, ok)

	// Verify "from" field is at the same level as other tx fields
	require.Equal(t, from.Hex(), txData["from"])

	// Verify tx fields are at the same level (flattened, not nested under "tx")
	require.NotNil(t, txData["nonce"])
	require.NotNil(t, txData["gas"])
	require.NotNil(t, txData["value"])
	require.NotNil(t, txData["hash"])
	require.NotNil(t, txData["chainId"])
	require.NotNil(t, txData["type"])
	// Signature fields allow deriving sender
	require.NotNil(t, txData["v"])
	require.NotNil(t, txData["r"])
	require.NotNil(t, txData["s"])
}

func TestBuildTxsWithSenders(t *testing.T) {
	tx1 := createSignedTestTransaction(t)
	tx2 := createSignedTestTransaction(t)

	txsWithSenders, err := buildTxsWithSenders(context.Background(), []*types.Transaction{tx1, tx2})
	require.NoError(t, err)
	require.Len(t, txsWithSenders, 2)

	// Verify both tx hashes are keys
	_, ok := txsWithSenders[tx1.Hash().Hex()]
	require.True(t, ok)
	_, ok = txsWithSenders[tx2.Hash().Hex()]
	require.True(t, ok)

	// Verify from addresses and tx fields are populated (flattened structure)
	for _, txData := range txsWithSenders {
		require.NotEmpty(t, txData["from"])
		require.NotNil(t, txData["nonce"])
		require.NotNil(t, txData["hash"])
	}
}

func TestGetSender(t *testing.T) {
	tx := createSignedTestTransaction(t)
	from, err := getSender(tx)
	require.NoError(t, err)
	require.NotEqual(t, common.Address{}, from)
}

func TestTxValidationMethodSet(t *testing.T) {
	methods := NewTxValidationMethodSet([]string{"eth_sendRawTransaction", "eth_sendBundle"})

	require.True(t, methods.Contains("eth_sendRawTransaction"))
	require.True(t, methods.Contains("eth_sendBundle"))
	require.False(t, methods.Contains("eth_getBalance"))
	require.False(t, methods.Contains(""))
}

func TestDefaultTxValidationMethods(t *testing.T) {
	methods := defaultTxValidationMethods()
	require.True(t, methods.Contains("eth_sendRawTransaction"))
	require.True(t, methods.Contains("eth_sendRawTransactionConditional"))
	require.True(t, methods.Contains("eth_sendBundle"))
}

func createSignedTestTransaction(t *testing.T) *types.Transaction {
	privateKey, err := crypto.GenerateKey()
	require.NoError(t, err)

	to := common.HexToAddress("0x0987654321098765432109876543210987654321")
	chainID := big.NewInt(1) // Use mainnet chain ID
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     1,
		GasFeeCap: big.NewInt(1000000000),
		GasTipCap: big.NewInt(1000000000),
		Gas:       21000,
		To:        &to,
		Value:     big.NewInt(1000000000000000000),
		Data:      []byte{},
	})

	signer := types.LatestSignerForChainID(chainID)
	signedTx, err := types.SignTx(tx, signer, privateKey)
	require.NoError(t, err)
	return signedTx
}

func TestValidateTransactions_SingleTx(t *testing.T) {
	tx := createSignedTestTransaction(t)

	validationCalled := false
	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		validationCalled = true
		return map[string]bool{tx.Hash().Hex(): false}, nil
	}

	// fail_open=false so a pass here can only come from the verdict itself.
	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: false}
	err := m.validate(context.Background(), "eth_sendRawTransaction", []*types.Transaction{tx})
	require.NoError(t, err)
	require.True(t, validationCalled)
}

func TestValidateTransactions_MissingVerdict_Rejected(t *testing.T) {
	for _, failOpen := range []bool{true, false} {
		t.Run(fmt.Sprintf("fail_open=%t", failOpen), func(t *testing.T) {
			var logBuf bytes.Buffer
			prev := log.Root()
			log.SetDefault(log.NewLogger(slog.NewJSONHandler(&logBuf, nil)))
			t.Cleanup(func() { log.SetDefault(prev) })

			txs := []*types.Transaction{createSignedTestTransaction(t), createSignedTestTransaction(t)}
			mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
				return map[string]bool{txs[0].Hash().Hex(): false}, nil
			}

			counter := txValidationResultsTotal.WithLabelValues("none", "eth_sendRawTransaction", "missing_verdict_rejected")
			before := testutil.ToFloat64(counter)
			m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: failOpen}
			err := m.validate(context.Background(), "eth_sendRawTransaction", txs)
			require.Equal(t, ErrTransactionRejected, err)
			require.Equal(t, before+1, testutil.ToFloat64(counter))

			var entry map[string]any
			for _, line := range bytes.Split(logBuf.Bytes(), []byte("\n")) {
				var e map[string]any
				if json.Unmarshal(line, &e) == nil && e["msg"] == "tx validation response missing verdicts, rejecting transactions" {
					entry = e
				}
			}
			require.NotNil(t, entry, "missing warning log; got logs:\n%s", logBuf.String())
			require.Equal(t, "WARN", entry["level"])
			require.Equal(t, txs[1].Hash().Hex(), entry["missing_tx_hashes"])
		})
	}
}

func TestValidateTransactions_EmptyResponse_Rejected(t *testing.T) {
	tx := createSignedTestTransaction(t)

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		return map[string]bool{}, nil
	}

	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: true}
	err := m.validate(context.Background(), "eth_sendRawTransaction", []*types.Transaction{tx})
	require.Equal(t, ErrTransactionRejected, err)
}

func TestValidateTransactions_AllowMissingVerdicts_Passes(t *testing.T) {
	for _, failOpen := range []bool{true, false} {
		t.Run(fmt.Sprintf("fail_open=%t", failOpen), func(t *testing.T) {
			txs := []*types.Transaction{createSignedTestTransaction(t), createSignedTestTransaction(t)}
			mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
				return map[string]bool{txs[0].Hash().Hex(): false}, nil
			}

			counter := txValidationResultsTotal.WithLabelValues("none", "eth_sendRawTransaction", "missing_verdict_allowed")
			before := testutil.ToFloat64(counter)
			m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: failOpen, allowMissingVerdicts: true}
			err := m.validate(context.Background(), "eth_sendRawTransaction", txs)
			require.NoError(t, err)
			require.Equal(t, before+1, testutil.ToFloat64(counter))
		})
	}
}

func TestValidateTransactions_AllowMissingVerdicts_UnauthorizedWins(t *testing.T) {
	txs := []*types.Transaction{createSignedTestTransaction(t), createSignedTestTransaction(t)}

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		return map[string]bool{txs[0].Hash().Hex(): true}, nil
	}

	rejectedCounter := txValidationResultsTotal.WithLabelValues("none", "eth_sendRawTransaction", "rejected")
	allowedCounter := txValidationResultsTotal.WithLabelValues("none", "eth_sendRawTransaction", "missing_verdict_allowed")
	rejectedBefore := testutil.ToFloat64(rejectedCounter)
	allowedBefore := testutil.ToFloat64(allowedCounter)
	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: true, allowMissingVerdicts: true}
	err := m.validate(context.Background(), "eth_sendRawTransaction", txs)
	require.Equal(t, ErrTransactionRejected, err)
	require.Equal(t, rejectedBefore+1, testutil.ToFloat64(rejectedCounter))
	require.Equal(t, allowedBefore, testutil.ToFloat64(allowedCounter))
}

func TestValidateTransactions_AllowMissingVerdicts_ServiceErrorFailClosed(t *testing.T) {
	tx := createSignedTestTransaction(t)

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		return nil, errors.New("service unavailable")
	}

	counter := txValidationResultsTotal.WithLabelValues("none", "eth_sendRawTransaction", "error_fail_closed")
	before := testutil.ToFloat64(counter)
	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: false, allowMissingVerdicts: true}
	err := m.validate(context.Background(), "eth_sendRawTransaction", []*types.Transaction{tx})
	require.Equal(t, ErrTransactionRejected, err)
	require.Equal(t, before+1, testutil.ToFloat64(counter))
}

func TestValidateTransactions_VerdictHashCaseInsensitive(t *testing.T) {
	tx := createSignedTestTransaction(t)

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		return map[string]bool{"0x" + strings.ToUpper(tx.Hash().Hex()[2:]): false}, nil
	}

	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: false}
	err := m.validate(context.Background(), "eth_sendRawTransaction", []*types.Transaction{tx})
	require.NoError(t, err)
}

func TestValidateTransactions_RejectionLogsSenderForUppercaseHash(t *testing.T) {
	var logBuf bytes.Buffer
	prev := log.Root()
	log.SetDefault(log.NewLogger(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { log.SetDefault(prev) })

	tx := createSignedTestTransaction(t)
	from, err := getSender(tx)
	require.NoError(t, err)

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		return map[string]bool{"0x" + strings.ToUpper(tx.Hash().Hex()[2:]): true}, nil
	}

	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: true}
	err = m.validate(context.Background(), "eth_sendRawTransaction", []*types.Transaction{tx})
	require.Equal(t, ErrTransactionRejected, err)

	var entry map[string]any
	for _, line := range bytes.Split(logBuf.Bytes(), []byte("\n")) {
		var e map[string]any
		if json.Unmarshal(line, &e) == nil && e["msg"] == "transaction rejected by validation middleware" {
			entry = e
		}
	}
	require.NotNil(t, entry, "missing rejection log; got logs:\n%s", logBuf.String())
	require.Equal(t, from.Hex(), entry["from"])
}

func TestValidateTransactions_MultipleTxs(t *testing.T) {
	txs := make([]*types.Transaction, 3)
	for i := 0; i < 3; i++ {
		txs[i] = createSignedTestTransaction(t)
	}

	callCount := 0
	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		callCount++
		// Verify the payload contains all 3 txs wrapped in "txs" field
		var request struct {
			Txs map[string]TransactionWithFrom `json:"txs"`
		}
		err := json.Unmarshal(payload, &request)
		require.NoError(t, err)
		require.Len(t, request.Txs, 3)
		// Verify each tx has "from" at the same level as other fields
		verdicts := make(map[string]bool, len(request.Txs))
		for txHash, txData := range request.Txs {
			require.NotEmpty(t, txData["from"])
			require.NotNil(t, txData["nonce"])
			verdicts[txHash] = false
		}
		return verdicts, nil
	}

	// fail_open=false so a pass here can only come from the verdicts themselves.
	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: false}
	err := m.validate(context.Background(), "eth_sendRawTransaction", txs)
	require.NoError(t, err)
	require.Equal(t, 1, callCount) // Should be a single batch call now
}

func TestValidateTransactions_RejectsUnauthorized(t *testing.T) {
	txs := make([]*types.Transaction, 3)
	for i := 0; i < 3; i++ {
		txs[i] = createSignedTestTransaction(t)
	}

	// Mark the second tx as unauthorized
	unauthorizedTxHash := txs[1].Hash().Hex()

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		return map[string]bool{
			unauthorizedTxHash: true,
		}, nil
	}

	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: true}
	err := m.validate(context.Background(), "eth_sendRawTransaction", txs)
	require.Error(t, err)
	require.Equal(t, ErrTransactionRejected, err)
}

func TestValidateTransactions_AllowsAuthorized(t *testing.T) {
	txs := make([]*types.Transaction, 3)
	for i := 0; i < 3; i++ {
		txs[i] = createSignedTestTransaction(t)
	}

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		// All txs are authorized (false = not unauthorized)
		result := make(map[string]bool)
		for _, tx := range txs {
			result[tx.Hash().Hex()] = false
		}
		return result, nil
	}

	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: true}
	err := m.validate(context.Background(), "eth_sendRawTransaction", txs)
	require.NoError(t, err)
}

func TestValidateTransactions_TooManyTxs(t *testing.T) {
	txs := make([]*types.Transaction, maxBundleTransactions+1)
	for i := 0; i <= maxBundleTransactions; i++ {
		txs[i] = createSignedTestTransaction(t)
	}

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		return map[string]bool{}, nil
	}

	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: true}
	err := m.validate(context.Background(), "eth_sendRawTransaction", txs)
	require.Error(t, err)
	require.Contains(t, err.Error(), "maximum allowed")
}

func TestValidateTransactions_ServiceError_AllowsThrough(t *testing.T) {
	tx := createSignedTestTransaction(t)

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		return nil, errors.New("service unavailable")
	}

	// With failOpen=true, service errors should allow transaction through
	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: true}
	err := m.validate(context.Background(), "eth_sendRawTransaction", []*types.Transaction{tx})
	require.NoError(t, err)
}

func TestValidateTransactions_ServiceError_FailClosed(t *testing.T) {
	tx := createSignedTestTransaction(t)

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		return nil, errors.New("service unavailable")
	}

	// With failOpen=false, service errors should reject transaction
	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: false}
	err := m.validate(context.Background(), "eth_sendRawTransaction", []*types.Transaction{tx})
	require.Error(t, err)
	require.Equal(t, ErrTransactionRejected, err)
}

func TestTxValidationClient_HTTPServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "POST", r.Method)
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		// No api key configured, so no x-api-key header is sent.
		require.Empty(t, r.Header.Values("X-Api-Key"))

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"unauthorized": {}}`))
	}))
	defer server.Close()

	client := NewTxValidationClient(TxValidationMiddlewareConfig{TimeoutSeconds: 5})
	unauthorized, err := client.Validate(context.Background(), server.URL, []byte(`{}`))
	require.NoError(t, err)
	require.Empty(t, unauthorized)
}

func TestTxValidationClient_SendsAPIKeyHeader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "secret-key", r.Header.Get("X-Api-Key"))

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"unauthorized": {}}`))
	}))
	defer server.Close()

	client := NewTxValidationClient(TxValidationMiddlewareConfig{TimeoutSeconds: 5, APIKey: "secret-key"})
	unauthorized, err := client.Validate(context.Background(), server.URL, []byte(`{}`))
	require.NoError(t, err)
	require.Empty(t, unauthorized)
}

func TestTxValidationClient_UnauthorizedResponse(t *testing.T) {
	txHash := "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"unauthorized": {"` + txHash + `": true}}`))
	}))
	defer server.Close()

	client := NewTxValidationClient(TxValidationMiddlewareConfig{TimeoutSeconds: 5})
	unauthorized, err := client.Validate(context.Background(), server.URL, []byte(`{}`))
	require.NoError(t, err)
	require.True(t, unauthorized[txHash])
}

func TestTxValidationClient_ErrorResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"unauthorized": {}, "errorCode": "ERR001", "errorMessage": "internal error"}`))
	}))
	defer server.Close()

	client := NewTxValidationClient(TxValidationMiddlewareConfig{TimeoutSeconds: 5})
	_, err := client.Validate(context.Background(), server.URL, []byte(`{}`))
	require.Error(t, err)
	require.Equal(t, ErrInternal, err)
}

func TestTxValidationClient_CanceledParentContextStillValidates(t *testing.T) {
	requestReachedServer := make(chan struct{}, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestReachedServer <- struct{}{}
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"unauthorized": {}}`))
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel parent request context before validation call

	client := NewTxValidationClient(TxValidationMiddlewareConfig{TimeoutSeconds: 5})
	unauthorized, err := client.Validate(ctx, server.URL, []byte(`{}`))
	require.NoError(t, err)
	require.Empty(t, unauthorized)

	select {
	case <-requestReachedServer:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("validation request did not reach server")
	}
}

func TestTxValidationClient_LogsConnTiming(t *testing.T) {
	var logBuf bytes.Buffer
	prev := log.Root()
	log.SetDefault(log.NewLogger(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { log.SetDefault(prev) })

	findLog := func(msg, reqID string) map[string]any {
		for _, line := range bytes.Split(logBuf.Bytes(), []byte("\n")) {
			var entry map[string]any
			if json.Unmarshal(line, &entry) == nil && entry["msg"] == msg && entry["req_id"] == reqID {
				return entry
			}
		}
		return nil
	}
	reqCtx := func(id string) context.Context {
		return context.WithValue(context.Background(), ContextKeyReqID, id) // nolint:staticcheck
	}

	t.Run("queued for a connection", func(t *testing.T) {
		release := make(chan struct{})
		reached := make(chan struct{}, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reached <- struct{}{}
			<-release
		}))
		defer server.Close()

		client := NewTxValidationClient(TxValidationMiddlewareConfig{MaxConnsPerHost: 1})
		client.timeout = 200 * time.Millisecond
		// Shares the pool but outlives client's timeout, so the only connection stays busy.
		holder := &TxValidationClient{client: client.client, timeout: 5 * time.Second}

		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = holder.Validate(reqCtx("holder"), server.URL, []byte(`{}`))
		}()
		<-reached

		_, err := client.Validate(reqCtx("queued"), server.URL, []byte(`{}`))
		require.ErrorIs(t, err, context.DeadlineExceeded)

		require.NotNil(t, findLog("tx validation conn queued", "queued"))
		require.Nil(t, findLog("tx validation got conn", "queued"))

		close(release)
		<-done
	})

	t.Run("got a connection", func(t *testing.T) {
		okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"unauthorized": {}}`))
		}))
		defer okServer.Close()

		_, err := NewTxValidationClient(TxValidationMiddlewareConfig{}).Validate(reqCtx("ok"), okServer.URL, []byte(`{}`))
		require.NoError(t, err)

		require.NotNil(t, findLog("tx validation conn queued", "ok"))
		entry := findLog("tx validation got conn", "ok")
		require.NotNil(t, entry)
		require.Contains(t, entry, "conn_queued_ms")
	})
}

func TestNewTxValidationClient_PoolConfig(t *testing.T) {
	transport := func(c *TxValidationClient) *http.Transport {
		return c.client.Transport.(*http.Transport)
	}

	def := transport(NewTxValidationClient(TxValidationMiddlewareConfig{}))
	require.Equal(t, defaultValidationMaxConnsPerHost, def.MaxConnsPerHost)
	require.Equal(t, defaultValidationMaxIdleConns, def.MaxIdleConns)
	require.Equal(t, defaultValidationMaxIdleConns, def.MaxIdleConnsPerHost)

	custom := transport(NewTxValidationClient(TxValidationMiddlewareConfig{MaxConnsPerHost: 64, MaxIdleConns: 48}))
	require.Equal(t, 64, custom.MaxConnsPerHost)
	require.Equal(t, 48, custom.MaxIdleConns)
	require.Equal(t, 48, custom.MaxIdleConnsPerHost)
}

func TestDecodeSignedTx(t *testing.T) {
	tx := createSignedTestTransaction(t)
	txBytes, err := tx.MarshalBinary()
	require.NoError(t, err)

	// Must have 0x prefix for hexutil.Bytes.UnmarshalText
	txHex := "0x" + common.Bytes2Hex(txBytes)

	decoded, err := decodeSignedTx(context.Background(), txHex)
	require.NoError(t, err)
	require.Equal(t, tx.Hash(), decoded.Hash())
}

func TestDecodeSignedTx_InvalidHex(t *testing.T) {
	_, err := decodeSignedTx(context.Background(), "not-valid-hex")
	require.Error(t, err)
}

func TestDecodeSignedTx_Missing0xPrefix(t *testing.T) {
	tx := createSignedTestTransaction(t)
	txBytes, err := tx.MarshalBinary()
	require.NoError(t, err)

	// Without 0x prefix, hexutil.Bytes.UnmarshalText returns error
	txHex := common.Bytes2Hex(txBytes)
	_, err = decodeSignedTx(context.Background(), txHex)
	require.Error(t, err)
}

func TestValidateTransactions_CanceledContext(t *testing.T) {
	tx := createSignedTestTransaction(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	mockValidation := func(ctx context.Context, endpoint string, payload []byte) (map[string]bool, error) {
		return nil, ctx.Err()
	}

	// Due to fail-open behavior, validation service errors
	// result in allowing the transaction through, not returning an error
	m := &txMiddlewareModule{endpoint: "http://test", fn: mockValidation, failOpen: true}
	err := m.validate(ctx, "eth_sendRawTransaction", []*types.Transaction{tx})
	require.NoError(t, err) // Transaction is allowed through
}

func TestTransactionsFromBundleReq(t *testing.T) {
	tx1 := createSignedTestTransaction(t)
	tx2 := createSignedTestTransaction(t)

	tx1Bytes, _ := tx1.MarshalBinary()
	tx2Bytes, _ := tx2.MarshalBinary()

	bundleParams := []interface{}{
		map[string]interface{}{
			"txs": []string{
				"0x" + common.Bytes2Hex(tx1Bytes),
				"0x" + common.Bytes2Hex(tx2Bytes),
			},
		},
	}
	paramsJSON, _ := json.Marshal(bundleParams)

	req := &RPCReq{
		Method: "eth_sendBundle",
		Params: paramsJSON,
	}

	txs, err := transactionsFromBundleReq(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, txs, 2)
}

func TestTransactionsFromBundleReq_EmptyBundle(t *testing.T) {
	bundleParams := []interface{}{
		map[string]interface{}{
			"txs": []string{},
		},
	}
	paramsJSON, _ := json.Marshal(bundleParams)

	req := &RPCReq{
		Method: "eth_sendBundle",
		Params: paramsJSON,
	}

	_, err := transactionsFromBundleReq(context.Background(), req)
	require.Error(t, err)
}
