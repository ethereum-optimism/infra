package integration_tests

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/ethereum-optimism/infra/proxyd"
	interopErrors "github.com/ethereum-optimism/optimism/op-core/interop"
	"github.com/ethereum-optimism/optimism/op-core/interop/messages"
	"github.com/ethereum-optimism/optimism/op-core/predeploys"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

const dummyHealthyRes = `{"id": 123, "jsonrpc": "2.0", "result": "dummy"}`

const errResTmpl = `{"error":{"code":%d,"message":"%s"},"id":1,"jsonrpc":"2.0"}`

func convertTxToReqParams(tx *types.Transaction) (string, error) {
	var bytes hexutil.Bytes
	bytes, err := tx.MarshalBinary()
	if err != nil {
		return "", err
	}

	return hexutil.Encode(bytes), nil
}

func fakeTxBuilder(txModifiers ...func(tx *types.AccessListTx)) *types.Transaction {
	checksumArgs := messages.ChecksumArgs{
		BlockNumber: 3519561,
		Timestamp:   1746536469,
		LogIndex:    1,
		ChainID:     eth.ChainIDFromUInt64(420120003),
		LogHash: messages.PayloadHashToLogHash(
			crypto.Keccak256Hash([]byte("Hello, World!")),
			common.HexToAddress("0x7A23c3fC3dA9a5364b97E0e4c47E7777BaE5C8Cd"),
		),
	}

	accessListEntries := messages.EncodeAccessList([]messages.Access{
		checksumArgs.Access(),
	})

	toAddress := common.HexToAddress("0x8f3Ddd0FBf3e78CA1D6cd17379eD88E261249B53")

	v, r, s := big.NewInt(0), big.NewInt(0), big.NewInt(0)
	r.SetString("32221253762185627567561170530332760991541284345642488431105080034438681047063", 10)
	s.SetString("53477774121840563707688019836183722736827235081472376095392631194490753506882", 10)

	accessListArgument := &types.AccessListTx{
		ChainID: big.NewInt(420120003),
		Nonce:   6,
		Value:   big.NewInt(0),
		To:      &toAddress,
		V:       v,
		R:       r,
		S:       s,
		AccessList: types.AccessList{
			{
				Address:     predeploys.CrossL2InboxAddr,
				StorageKeys: accessListEntries,
			},
		},
	}

	for _, opt := range txModifiers {
		opt(accessListArgument)
	}

	return types.NewTx(accessListArgument)
}

func TestInteropValidation_NormalFlow(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()

	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	errResp1 := fmt.Sprintf(errResTmpl, -32000, interopErrors.ErrConflict.Error())
	badValidatingBackend1 := NewMockBackend(SingleResponseHandler(409, errResp1))
	defer badValidatingBackend1.Close()

	errResp2 := fmt.Sprintf(errResTmpl, -32000, interopErrors.ErrDataCorruption.Error())
	badValidatingBackend2 := NewMockBackend(SingleResponseHandler(400, errResp2))
	defer badValidatingBackend2.Close()

	goodValidatingBackend1 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodValidatingBackend1.Close()

	badInteropFilterUrl1 := badValidatingBackend1.URL()
	badInteropFilterUrl2 := badValidatingBackend2.URL()
	goodInteropFilterUrl := goodValidatingBackend1.URL()

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt // Don't perform rate limiting in this test since we're only testing interop validation.

	expectedErrResp1 := fmt.Sprintf(errResTmpl, -320600, interopErrors.ErrConflict.Error())       // although the backend returns -32000, proxyd should correctly map it to -320600
	expectedErrResp2 := fmt.Sprintf(errResTmpl, -321501, interopErrors.ErrDataCorruption.Error()) // although the backend returns -32000, proxyd should correctly map it to -321501

	type respDetails struct {
		code         int
		jsonResponse []byte
	}
	type testCase struct {
		name                  string
		strategy              proxyd.InteropValidationStrategy
		urls                  []string
		expectedResp          respDetails
		possibilities         []respDetails
		multiplePossibilities bool
	}
	cases := []testCase{
		{
			name:     "first-filter strategy with first url returning error",
			strategy: proxyd.FirstFilterStrategy,
			urls:     []string{badInteropFilterUrl1, goodInteropFilterUrl},
			expectedResp: respDetails{
				code:         409,
				jsonResponse: []byte(expectedErrResp1),
			},
		},
		{
			name:     "legacy first-supervisor value routes to first-filter strategy",
			strategy: proxyd.LegacyFirstSupervisorStrategy,
			urls:     []string{badInteropFilterUrl1, goodInteropFilterUrl},
			expectedResp: respDetails{
				code:         409,
				jsonResponse: []byte(expectedErrResp1),
			},
		},
		{
			// The default (empty) strategy now resolves to agreement with unanimity,
			// so every configured url must accept for the tx to pass.
			name:     "default strategy with all urls returning success",
			strategy: proxyd.EmptyStrategy,
			urls:     []string{goodInteropFilterUrl, goodInteropFilterUrl},
			expectedResp: respDetails{
				code:         200,
				jsonResponse: []byte(dummyHealthyRes),
			},
		},
		{
			name:     "multicall strategy with atleast one good url",
			strategy: proxyd.MulticallStrategy,
			urls:     []string{badInteropFilterUrl1, goodInteropFilterUrl},
			expectedResp: respDetails{
				code:         200,
				jsonResponse: []byte(dummyHealthyRes),
			},
		},
		{
			name:                  "multicall strategy with all bad urls",
			strategy:              proxyd.MulticallStrategy,
			urls:                  []string{badInteropFilterUrl1, badInteropFilterUrl2},
			multiplePossibilities: true,
			possibilities: []respDetails{
				{
					code:         409, // http code corresponding to interopErrors.ErrDataCorruption from interopRPCErrorMap
					jsonResponse: []byte(expectedErrResp1),
				},
				{
					code:         422, // http code corresponding to interopErrors.ErrDataCorruption from interopRPCErrorMap
					jsonResponse: []byte(expectedErrResp2),
				},
			},
		},
	}

	fakeInteropReqParams, err := convertTxToReqParams(fakeTxBuilder())
	require.NoError(t, err)

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			config.InteropValidationConfig.Strategy = c.strategy
			config.InteropValidationConfig.Urls = c.urls
			_, shutdown, err := proxyd.Start(config)
			require.NoError(t, err)
			defer shutdown()

			client := NewProxydClient("http://127.0.0.1:8545")
			for i := 0; i < 5; i++ {
				sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
				observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
				require.NoError(t, err, "iteration %d", i)

				if c.multiplePossibilities {
					onePossibilityMatched := false
					for _, expectedResp := range c.possibilities {
						if expectedResp.code == observedCode {
							RequireEqualJSON(t, expectedResp.jsonResponse, observedResp)
							onePossibilityMatched = true
							break
						}
					}
					require.True(t, onePossibilityMatched, "could not find any expectated possibility matching the observed response code: observed status code %d", observedCode)
				} else {
					require.Equal(t, c.expectedResp.code, observedCode, "iteration %d: response observed: %s", i, string(observedResp))
					RequireEqualJSON(t, c.expectedResp.jsonResponse, observedResp)
				}
			}
		})
	}
}

func TestInteropValidation_ReqSizeLimit(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()

	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	type testCase struct {
		name                   string
		reqSizeLimit           int
		expectedHTTPCode       int
		expectedRpcCode        int
		expectedErrSubStr      string
		expectedCallsToBackend int
		withInteropTxn         bool
	}
	cases := []testCase{
		{
			name:                   "Req params size limit of 1 byte",
			reqSizeLimit:           1,
			expectedHTTPCode:       413,
			expectedRpcCode:        -32021,
			expectedErrSubStr:      "request body too large",
			expectedCallsToBackend: 0,
			withInteropTxn:         true,
		},
		{
			name:                   "Req params size limit of 1000 bytes (2000 hex characters)",
			reqSizeLimit:           1000,
			expectedHTTPCode:       200,
			expectedErrSubStr:      "",
			expectedCallsToBackend: 1,
			withInteropTxn:         true,
		},
		{
			name:                   "Req params size limit of 0 or not provided",
			expectedHTTPCode:       200,
			expectedErrSubStr:      "",
			expectedCallsToBackend: 1,
			withInteropTxn:         true,
		},
		{
			name:                   "Req params size limit of 1 byte but the transaction is not an interop one so rate limit check is skipped",
			reqSizeLimit:           1,
			expectedHTTPCode:       200,
			expectedErrSubStr:      "",
			expectedCallsToBackend: 0,
			withInteropTxn:         false,
		},
	}

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt // Don't perform rate limiting in this test since we're only testing interop validation.

	fakeInteropReqParams, err := convertTxToReqParams(fakeTxBuilder())
	require.NoError(t, err)

	fakeNonInteropReqParams, err := convertTxToReqParams(fakeTxBuilder(func(tx *types.AccessListTx) {
		tx.AccessList = nil
	}))
	require.NoError(t, err)

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			validatingBackend1 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
			defer validatingBackend1.Close()

			validatingBackend2 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
			defer validatingBackend2.Close()

			config.InteropValidationConfig.ReqSizeLimit = c.reqSizeLimit
			config.InteropValidationConfig.Urls = []string{validatingBackend1.URL(), validatingBackend2.URL()}

			_, shutdown, err := proxyd.Start(config)
			require.NoError(t, err)
			defer shutdown()

			client := NewProxydClient("http://127.0.0.1:8545")
			var sendRawTransaction []byte
			if c.withInteropTxn {
				sendRawTransaction = makeSendRawTransaction(fakeInteropReqParams)
			} else {
				sendRawTransaction = makeSendRawTransaction(fakeNonInteropReqParams)
			}
			observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
			require.NoError(t, err)

			require.Equal(t, c.expectedHTTPCode, observedCode)
			require.Contains(t, string(observedResp), c.expectedErrSubStr)

			if c.expectedRpcCode != 0 {
				require.Contains(t, string(observedResp), fmt.Sprintf("\"code\":%d", c.expectedRpcCode))
			}

			require.Equal(t, len(validatingBackend1.requests), c.expectedCallsToBackend)
		})
	}
}

func TestInteropValidation_AccessListSizeLimit(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()

	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	type testCase struct {
		name                   string
		accessListSizeLimit    int
		expectedHTTPCode       int
		expectedRpcCode        int
		expectedErrSubStr      string
		expectedCallsToBackend int
	}
	cases := []testCase{
		{
			name:                   "access list size limit of 1",
			accessListSizeLimit:    1,
			expectedHTTPCode:       413,
			expectedRpcCode:        -32022,
			expectedErrSubStr:      "access list out of bounds",
			expectedCallsToBackend: 0,
		},
		{
			name:                   "access list size limit of 2",
			accessListSizeLimit:    2,
			expectedHTTPCode:       200,
			expectedErrSubStr:      "",
			expectedCallsToBackend: 1,
		},
		{
			name:                   "access list size limit of 0 or not provided",
			expectedHTTPCode:       200,
			expectedErrSubStr:      "",
			expectedCallsToBackend: 1,
		},
	}

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt // Don't perform rate limiting in this test since we're only testing interop validation.

	fakeInteropReqParams, err := convertTxToReqParams(fakeTxBuilder())
	require.NoError(t, err)

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			validatingBackend1 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
			defer validatingBackend1.Close()

			validatingBackend2 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
			defer validatingBackend2.Close()

			config.InteropValidationConfig.AccessListSizeLimit = c.accessListSizeLimit
			config.InteropValidationConfig.Urls = []string{validatingBackend1.URL(), validatingBackend2.URL()}

			_, shutdown, err := proxyd.Start(config)
			require.NoError(t, err)
			defer shutdown()

			client := NewProxydClient("http://127.0.0.1:8545")
			sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
			observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
			require.NoError(t, err)

			require.Equal(t, c.expectedHTTPCode, observedCode)
			require.Contains(t, string(observedResp), c.expectedErrSubStr)

			if c.expectedRpcCode != 0 {
				require.Contains(t, string(observedResp), fmt.Sprintf("\"code\":%d", c.expectedRpcCode))
			}

			require.Equal(t, len(validatingBackend1.requests), c.expectedCallsToBackend)
		})
	}
}

func TestInteropValidation_Deduplication(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()

	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	validatingBackend1 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer validatingBackend1.Close()

	validatingBackend2 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer validatingBackend2.Close()

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt // Don't perform basic rate limiting in this test since we're only testing interop validation.
	config.InteropValidationConfig.Urls = []string{validatingBackend1.URL(), validatingBackend2.URL()}

	fakeTx := fakeTxBuilder(func(tx *types.AccessListTx) {
		// corresponds to ["0x01...", "0x03..."] storage keys
		checksumArgs1 := messages.ChecksumArgs{
			BlockNumber: 3519561,
			Timestamp:   1746536469,
			LogIndex:    1,
			ChainID:     eth.ChainIDFromUInt64(420120003),
			LogHash: messages.PayloadHashToLogHash(
				crypto.Keccak256Hash([]byte("Hello, World!")),
				common.HexToAddress("0x7A23c3fC3dA9a5364b97E0e4c47E7777BaE5C8Cd"),
			),
		}

		// corresponds to ["0x01...", "0x02...","0x03..."] storage keys
		// (0x02 is the chainIDExtension entry which is a consequence of a larger than uint64 chainID)
		bigchainId, _ := new(big.Int).SetString("42012000398765432123456765432", 10)
		checksumArgs2 := messages.ChecksumArgs{
			BlockNumber: 3519561,
			Timestamp:   1746536469,
			LogIndex:    1,
			ChainID:     eth.ChainIDFromBig(bigchainId),
			LogHash: messages.PayloadHashToLogHash(
				crypto.Keccak256Hash([]byte("Hello, World!")),
				common.HexToAddress("0x7A23c3fC3dA9a5364b97E0e4c47E7777BaE5C8Cd"),
			),
		}

		accessListEntries := messages.EncodeAccessList([]messages.Access{
			checksumArgs1.Access(), // 2 entries
			checksumArgs2.Access(), // 3 entries
		})

		tx.AccessList = types.AccessList{
			{
				Address:     predeploys.CrossL2InboxAddr,
				StorageKeys: accessListEntries,
			},
		}

		// forcing duplication by:
		// duplicating the 0x01 entry of second access list entry to the 0x01 entry of the first access list entry
		zeroX01EntryOfFirstAccessList := tx.AccessList[0].StorageKeys[0]
		tx.AccessList[0].StorageKeys[2] = zeroX01EntryOfFirstAccessList

		// duplicating the 0x03 entry of second access list entry to the 0x03 entry of the first access list entry
		zeroX03EntryOfFirstAccessList := tx.AccessList[0].StorageKeys[1]
		tx.AccessList[0].StorageKeys[4] = zeroX03EntryOfFirstAccessList

		// duplicating the entire access list
		tx.AccessList = append(tx.AccessList, tx.AccessList[0]) // ends up with 10 entries (2x of the five original entries)
	})

	fakeInteropReqParams, err := convertTxToReqParams(fakeTx)
	require.NoError(t, err)

	sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)

	// The size limit applies to the access list proxyd forwards: the raw 10 entries, since the
	// backend receives the signed transaction unchanged. proxyd's own filter call still gets the
	// deduplicated 5 entries.
	{
		var fakeTxStorageEntries []common.Hash
		for _, tuple := range fakeTx.AccessList() {
			require.Equal(t, predeploys.CrossL2InboxAddr, tuple.Address)
			fakeTxStorageEntries = append(fakeTxStorageEntries, tuple.StorageKeys...)
		}
		require.Equal(t, 10, len(fakeTxStorageEntries))
	}

	config.InteropValidationConfig.AccessListSizeLimit = 9

	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	firstShutdownAlreadyCalled := false
	defer func() {
		if !firstShutdownAlreadyCalled {
			shutdown()
		}
	}()

	client := NewProxydClient("http://127.0.0.1:8545")

	observedResp, observedCode, err := client.SendRequest(sendRawTransaction)

	require.NoError(t, err)
	require.Equal(t, 413, observedCode, "10 forwarded entries must exceed a limit of 9, even though 5 are distinct")
	require.Contains(t, string(observedResp), fmt.Sprintf("\"code\":%d", -32022))
	require.Contains(t, string(observedResp), "access list out of bounds")
	require.Equal(t, len(validatingBackend1.requests), 0)

	shutdown()
	firstShutdownAlreadyCalled = true

	config.InteropValidationConfig.AccessListSizeLimit = 10

	_, shutdown, err = proxyd.Start(config)
	require.NoError(t, err)
	defer shutdown()

	_, observedCode, err = client.SendRequest(sendRawTransaction)
	require.NoError(t, err)
	require.Equal(t, 200, observedCode)
	require.Equal(t, len(validatingBackend1.requests), 1)

	var filterReq struct {
		Params []json.RawMessage `json:"params"`
	}
	require.NoError(t, json.Unmarshal(validatingBackend1.requests[0].Body, &filterReq))
	var filterEntries []common.Hash
	require.NoError(t, json.Unmarshal(filterReq.Params[0], &filterEntries))
	require.Len(t, filterEntries, 5, "the filter call must carry the deduplicated entries")
}

func TestInteropValidation_StaticParseAccessPrevalidationCheck(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()

	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt // Don't perform basic rate limiting in this test since we're only testing interop validation.

	config.InteropValidationConfig.AccessListSizeLimit = 2 // only 2 entries are allowed in the access list

	validatingBackend1 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer validatingBackend1.Close()

	config.InteropValidationConfig.Urls = []string{validatingBackend1.URL()}

	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	defer shutdown()

	client := NewProxydClient("http://127.0.0.1:8545")

	// subroutine for checking the bad path
	// i.e. a request with an invalid access list that is rejected by the ParseAccess check itself
	// without needing to reach the validating backend (interop filter)
	{
		wrongTx := fakeTxBuilder(func(tx *types.AccessListTx) {
			// make the access list's storage keys invalid enough to be failed by the ParseAccess check itself
			tx.AccessList[0].StorageKeys = []common.Hash{
				common.HexToHash("0x123"),
				common.HexToHash("0x456"),
			}
		})

		wrongInteropReqParams, err := convertTxToReqParams(wrongTx)
		require.NoError(t, err)

		sendRawTransactionWithWrongAccessList := makeSendRawTransaction(wrongInteropReqParams)
		observedResp, observedCode, err := client.SendRequest(sendRawTransactionWithWrongAccessList)
		require.NoError(t, err)
		require.Equal(t, 400, observedCode)
		require.Contains(t, string(observedResp), fmt.Sprintf("\"code\":%d", -32602))

		// request failed aptly without needing to reach the validating backend (interop filter)
		require.Equal(t, len(validatingBackend1.requests), 0)
	}

	// subroutine for checking the good path
	// i.e. a request with a valid access list that is validated by the ParseAccess check itself
	// is allowed to the validating backend (interop filter) for potentially other validation checks which can only be performed by the interop filter
	{
		rightTx := fakeTxBuilder()
		rightInteropReqParams, err := convertTxToReqParams(rightTx)
		require.NoError(t, err)

		sendRawTransactionWithRightAccessList := makeSendRawTransaction(rightInteropReqParams)
		_, observedCode, err := client.SendRequest(sendRawTransactionWithRightAccessList)
		require.NoError(t, err)
		require.Equal(t, 200, observedCode)
		require.Equal(t, len(validatingBackend1.requests), 1)
	}

}

func TestInteropValidation_SenderRateLimit(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()

	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt // Don't perform basic rate limiting in this test since we're only testing interop validation.

	config.InteropValidationConfig.RateLimit.Enabled = true
	config.InteropValidationConfig.RateLimit.Limit = 1
	config.InteropValidationConfig.RateLimit.Interval = proxyd.TOMLDuration(2 * time.Second)

	validatingBackend1 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer validatingBackend1.Close()

	validatingBackend2 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer validatingBackend2.Close()

	config.InteropValidationConfig.Urls = []string{validatingBackend1.URL(), validatingBackend2.URL()}

	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	defer shutdown()

	client := NewProxydClient("http://127.0.0.1:8545")
	fakeInteropReqParams, err := convertTxToReqParams(fakeTxBuilder())
	require.NoError(t, err)
	interopSendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)

	nonInteropReqParams, err := convertTxToReqParams(fakeTxBuilder(
		func(tx *types.AccessListTx) {
			tx.AccessList = nil
		},
	))
	require.NoError(t, err)
	nonInteropSendRawTransaction := makeSendRawTransaction(nonInteropReqParams)

	_, observedCode1, err1 := client.SendRequest(interopSendRawTransaction)
	observedResp2, observedCode2, err2 := client.SendRequest(interopSendRawTransaction)

	// ensuring the first call succeeded
	require.NoError(t, err1)
	require.Equal(t, 200, observedCode1)

	require.Equal(t, len(validatingBackend1.requests), 1)

	// ensuring the second call failed due to rate limiting
	require.NoError(t, err2)
	require.Equal(t, 429, observedCode2)
	require.Contains(t, string(observedResp2), "sender is over rate limit")
	require.Contains(t, string(observedResp2), fmt.Sprintf("\"code\":%d", -32017))

	// ensuring that the second call didn't contribute to additional validating backend (interop filter) requests
	require.Equal(t, len(validatingBackend1.requests), 1)

	// make a non-interop request to ensure that it succeeds despite the breaked rate limit depicting that the rate limit is not applied to non-interop requests
	{
		_, observedCode, err := client.SendRequest(nonInteropSendRawTransaction)

		// ensuring that this call succeeded despite the breached interop rate limit
		require.NoError(t, err)
		require.Equal(t, 200, observedCode)

		// ensure that the rate limit is still breached by making an interop transaction
		observedResp, observedCode, err := client.SendRequest(interopSendRawTransaction)
		require.NoError(t, err)
		require.Equal(t, 429, observedCode)
		require.Contains(t, string(observedResp), "sender is over rate limit")
		require.Contains(t, string(observedResp), fmt.Sprintf("\"code\":%d", -32017))
	}

	// waiting for the rate limit to reset
	time.Sleep(2100 * time.Millisecond)

	// ensuring the third call succeeds
	_, observedCode3, err3 := client.SendRequest(interopSendRawTransaction)
	require.NoError(t, err3)
	require.Equal(t, 200, observedCode3)

	// ensuring that this call did contribute to additional validating backend (interop filter) requests due to being within the rate limit
	require.Equal(t, len(validatingBackend1.requests), 2)
}

func TestInteropValidation_HealthAwareLoadBalancingStrategy_SomeHealthyBackends(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()

	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	errResp1 := fmt.Sprintf(errResTmpl, -32000, interopErrors.ErrConflict.Error())
	badHealthyBackend1 := NewMockBackend(SingleResponseHandler(409, errResp1))
	defer badHealthyBackend1.Close()

	errResp2 := fmt.Sprintf(errResTmpl, -32000, interopErrors.ErrDataCorruption.Error())
	badHealthyBackend2 := NewMockBackend(SingleResponseHandler(400, errResp2))
	defer badHealthyBackend2.Close()

	errResp3 := fmt.Sprintf(errResTmpl, -32000, "unknown error 1")
	unhealthyBackend1 := NewMockBackend(SingleResponseHandler(500, errResp3))
	defer unhealthyBackend1.Close()

	errResp4 := fmt.Sprintf(errResTmpl, -32000, "unknown error 2")
	unhealthyBackend2 := NewMockBackend(SingleResponseHandler(501, errResp4))
	defer unhealthyBackend2.Close()

	errResp5 := fmt.Sprintf(errResTmpl, -32000, "unknown error 3")
	unhealthyBackend3 := NewMockBackend(SingleResponseHandler(502, errResp5))
	defer unhealthyBackend3.Close()

	expectedErrResp1 := fmt.Sprintf(errResTmpl, -320600, interopErrors.ErrConflict.Error())       // although the backend returns -32000, proxyd should correctly map it to -320600
	expectedErrResp2 := fmt.Sprintf(errResTmpl, -321501, interopErrors.ErrDataCorruption.Error()) // although the backend returns -32000, proxyd should correctly map it to -321501

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt // Don't perform rate limiting in this test since we're only testing interop validation.

	fakeInteropReqParams, err := convertTxToReqParams(fakeTxBuilder())
	require.NoError(t, err)

	config.InteropValidationConfig.Strategy = proxyd.HealthAwareLoadBalancingStrategy
	config.InteropValidationConfig.Urls = []string{
		unhealthyBackend1.URL(),
		unhealthyBackend2.URL(),
		badHealthyBackend1.URL(),
		badHealthyBackend2.URL(),
		unhealthyBackend3.URL(),
	}

	type BackendToRequestCountsExpectation struct {
		unhealthyBackend1  int
		unhealthyBackend2  int
		badHealthyBackend1 int
		badHealthyBackend2 int
		unhealthyBackend3  int
	}

	assertExpectations := func(t *testing.T, b BackendToRequestCountsExpectation) {
		require.Equal(t, b.unhealthyBackend1, len(unhealthyBackend1.requests), "unhealthyBackend1 should have received %d requests", b.unhealthyBackend1)
		require.Equal(t, b.unhealthyBackend2, len(unhealthyBackend2.requests), "unhealthyBackend2 should have received %d requests", b.unhealthyBackend2)
		require.Equal(t, b.badHealthyBackend1, len(badHealthyBackend1.requests), "badHealthyBackend1 should have received %d requests", b.badHealthyBackend1)
		require.Equal(t, b.badHealthyBackend2, len(badHealthyBackend2.requests), "badHealthyBackend2 should have received %d requests", b.badHealthyBackend2)
		require.Equal(t, b.unhealthyBackend3, len(unhealthyBackend3.requests), "unhealthyBackend3 should have received %d requests", b.unhealthyBackend3)
	}

	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	defer shutdown()

	client := NewProxydClient("http://127.0.0.1:8545")

	expectations := BackendToRequestCountsExpectation{
		unhealthyBackend1:  0,
		unhealthyBackend2:  0,
		badHealthyBackend1: 0,
		badHealthyBackend2: 0,
		unhealthyBackend3:  0,
	}

	// should start with no requests made to any of the backends obviously
	assertExpectations(t, expectations)

	// First request
	// expectation:
	// - unhealthyBackend1 should receive 1 request only to realise that it's unhealthy
	// - unhealthyBackend2 should receive the next request only to realise that it's unhealthy as well
	// - badHealthyBackend1 should receive 1 request and return with a bad validation response yet representing a healthy response
	// - badHealthyBackend2, unhealthyBackend3 should receive 0 requests because of the request already have being treated by badHealthyBackend1
	t.Run("First Request", func(t *testing.T) {
		fmt.Println("\t\t- Request should go through unhealthyBackend1(backed called) -> unhealthyBackend2(backend called) -> badHealthyBackend1(backend called)\n ")

		sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
		observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
		require.NoError(t, err)

		require.Equal(t, 409, observedCode)
		require.JSONEq(t, string(observedResp), expectedErrResp1)

		// Wait a moment to ensure all requests are processed
		time.Sleep(100 * time.Millisecond)

		// The health-aware load balancing strategy should have tried all unhealthy backends
		// before finding the healthy one (badHealthyBackend1)
		expectations.unhealthyBackend1++
		expectations.unhealthyBackend2++
		expectations.badHealthyBackend1++

		assertExpectations(t, expectations)
	})

	// second request
	// expectation:
	// - next backend to be tried is badHealthyBackend2 (as per it's turn considering the fact that badHealthyBackend1 served the last request)
	// - badHealthyBackend2 should receive 1 request and return with a healthy (though non-successful) validation response
	// - the fact that it responds healthily, unhealthyBackend3 should still be untouched and receive 0 requests
	t.Run("Second request", func(t *testing.T) {
		fmt.Println("\t\t- Request should go through badHealthyBackend2(backend called) only")
		sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
		observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
		require.NoError(t, err)

		require.Equal(t, 422, observedCode)
		require.JSONEq(t, string(observedResp), expectedErrResp2)

		// the next backend to be tried should be badHealthyBackend2
		// so, only its request count should have been incremented
		expectations.badHealthyBackend2++
		assertExpectations(t, expectations)

		time.Sleep(100 * time.Millisecond)
	})

	// third request
	// expectation
	// - unhealthyBackend3 gets tried only to realise that it's unhealthy
	// - circularly, the first backend i.e. unhealthyBackend1, unhealthyBackend2 gets tried again but request won't be sent to it because it's already flagged as an unhealthy backend
	// - finally, the badHealthyBackend1 should receive a new request to return a healthy (though non-successful) response
	t.Run("Third request", func(t *testing.T) {
		fmt.Println("\t\t- Request should go through unhealthyBackend3(backend called) -> unhealthyBackend1(backend skipped) -> unhealthyBackend2(backend skipped) -> badHealthyBackend1(backend called)\n ")

		sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
		observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
		require.NoError(t, err)

		require.Equal(t, 409, observedCode)
		require.JSONEq(t, string(observedResp), expectedErrResp1)

		expectations.unhealthyBackend3 += 1
		expectations.unhealthyBackend1 += 0 // being already marked as unhealthy and the unhealthiness timeout not yet expired, it should not be tried again
		expectations.unhealthyBackend2 += 0 // being already marked as unhealthy and the unhealthiness timeout not yet expired, it should not be tried again

		expectations.badHealthyBackend1 += 1 // the request tries the badHealthyBackend1 again as the next available healthy backend
		assertExpectations(t, expectations)
	})

	// fourth request:
	// expectation:
	// - the next backend to be tried should be badHealthyBackend2, which suddenly returns a healthy response incrementing its request count alone
	t.Run("Fourth request", func(t *testing.T) {
		fmt.Println("\t\t- Request should go through badHealthyBackend2(backend called) only")

		sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
		observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
		require.NoError(t, err)

		require.Equal(t, 422, observedCode)
		require.JSONEq(t, string(observedResp), expectedErrResp2)

		// badHealthyBackend2 being the next backend to be tried, should have received another request
		// being a healthy backend, the request stops at it after a receiving a response
		expectations.badHealthyBackend2++

		assertExpectations(t, expectations)
	})

	// wait for the unhealthiness timeout to expire before trying the next request
	fmt.Println("\nWaiting 10 seconds for the unhealthiness timeout to expire...")
	time.Sleep(10 * time.Second) // default one
	fmt.Println("Done, proceeding with the test...\n ")

	// remember, the last request was served healthily (even if non-successful) from badHealthyBackend2
	// so the next request request should go through all the unhealthy backends again while making the requests to the backend because the unhealthiness timeout has expired

	// fifth request
	// expectation:
	// - backends should be retried from after badHealthyBackend2 again, until receiving a healthy response i.e. from badHealthyBackend1 after trying all the unhealthy backends
	t.Run("Fifth request", func(t *testing.T) {
		fmt.Println("\t\t- Request should go through unhealthyBackend3(backend called) -> unhealthyBackend1(backend called) -> unhealthyBackend2(backend called) -> badHealthyBackend1(backend called)\n ")

		sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
		observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
		require.NoError(t, err)

		require.Equal(t, 409, observedCode)
		require.JSONEq(t, string(observedResp), expectedErrResp1)

		// all backends should be called with a request again due to the expiration of the unhealthiness timeout
		// meaning all the backends should be called circularly until receiving a healthy response from badHealthyBackend1 (the nearest healthy backend)
		expectations.unhealthyBackend3 += 1
		expectations.unhealthyBackend1 += 1
		expectations.unhealthyBackend2 += 1
		expectations.badHealthyBackend1 += 1

		assertExpectations(t, expectations)
	})
}

func TestInteropValidation_HealthAwareLoadBalancingStrategy_NoHealthyBackends_CustomUnhealthinessTimeout(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()

	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	errResp1 := fmt.Sprintf(errResTmpl, -32000, "unknown error 1")
	unhealthyBackend1 := NewMockBackend(SingleResponseHandler(500, errResp1))
	defer unhealthyBackend1.Close()

	errResp2 := fmt.Sprintf(errResTmpl, -32000, "unknown error 2")
	unhealthyBackend2 := NewMockBackend(SingleResponseHandler(501, errResp2))
	defer unhealthyBackend2.Close()

	errResp3 := fmt.Sprintf(errResTmpl, -32000, "unknown error 3")
	unhealthyBackend3 := NewMockBackend(SingleResponseHandler(502, errResp3))
	defer unhealthyBackend3.Close()

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt // Don't perform rate limiting in this test since we're only testing interop validation.

	fakeInteropReqParams, err := convertTxToReqParams(fakeTxBuilder())
	require.NoError(t, err)

	type BackendToRequestCountsExpectation struct {
		unhealthyBackend1 int
		unhealthyBackend2 int
		unhealthyBackend3 int
	}

	assertExpectations := func(t *testing.T, b BackendToRequestCountsExpectation) {
		require.Equal(t, b.unhealthyBackend1, len(unhealthyBackend1.requests), "unhealthyBackend1 should have received %d requests", b.unhealthyBackend1)
		require.Equal(t, b.unhealthyBackend2, len(unhealthyBackend2.requests), "unhealthyBackend2 should have received %d requests", b.unhealthyBackend2)
		require.Equal(t, b.unhealthyBackend3, len(unhealthyBackend3.requests), "unhealthyBackend3 should have received %d requests", b.unhealthyBackend3)
	}

	config.InteropValidationConfig.Strategy = proxyd.HealthAwareLoadBalancingStrategy
	config.InteropValidationConfig.LoadBalancingUnhealthinessTimeout = 5 * time.Second
	config.InteropValidationConfig.Urls = []string{
		unhealthyBackend1.URL(),
		unhealthyBackend2.URL(),
		unhealthyBackend3.URL(),
		"http://bad-url-6969.com",
	}

	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	defer shutdown()

	expectedResp := `{"jsonrpc":"2.0","error":{"code":-32000,"message":"no healthy interop filter backends found"},"id":1}`

	client := NewProxydClient("http://127.0.0.1:8545")

	expectations := BackendToRequestCountsExpectation{
		unhealthyBackend1: 0,
		unhealthyBackend2: 0,
		unhealthyBackend3: 0,
	}

	// should start with no requests made to any of the backends obviously
	assertExpectations(t, expectations)

	// first request
	// expectation:
	// all backends should be tried and the response should show that none of them were found to be healthy
	t.Run("First request", func(t *testing.T) {
		fmt.Println("\t\t- Request should go through unhealthyBackend1(backend called) -> unhealthyBackend2(backend called) -> unhealthyBackend3(backend called) ->`http://bad-url-6969.com` (also called)\n ")

		sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
		observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
		require.NoError(t, err)

		require.Equal(t, 500, observedCode)
		require.JSONEq(t, string(observedResp), expectedResp)

		// Wait a moment to ensure all requests are processed
		time.Sleep(100 * time.Millisecond)

		// The health-aware load balancing strategy should have tried all unhealthy backends
		// so as to realise that none of them are healthy
		expectations.unhealthyBackend1++
		expectations.unhealthyBackend2++
		expectations.unhealthyBackend3++

		assertExpectations(t, expectations)
	})

	// second request
	// expectation:
	// all the backends should be seen as unhealthy and be ignored
	t.Run("Second request", func(t *testing.T) {
		fmt.Println("\t\t- Request should go through unhealthyBackend1(backend skipped) -> unhealthyBackend2(backend skipped) -> unhealthyBackend3(backend skipped) ->`http://bad-url-6969.com` (also skipped)\n ")

		sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
		observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
		require.NoError(t, err)

		require.Equal(t, 500, observedCode)
		require.JSONEq(t, string(observedResp), expectedResp)

		// these backends should stay the same as before as they shouldn't have been touched
		// because the load balancing strategy should have seen them already marked as unhealthy within the unhealthiness timeout
		expectations.unhealthyBackend1 += 0
		expectations.unhealthyBackend2 += 0
		expectations.unhealthyBackend3 += 0
	})

	// wait for the unhealthiness timeout to expire before trying the next request
	fmt.Println("\nWaiting 5 seconds for the unhealthiness timeout to expire...")
	time.Sleep(5 * time.Second)
	fmt.Println("Done, proceeding with the test...\n ")

	// third request
	// expectation:
	// all backends should be tried because of expired unhealthiness timeout and the response should show that none of them were found to be healthy
	t.Run("Third request", func(t *testing.T) {
		fmt.Println("\t\t- Request should go through unhealthyBackend1(backend called) -> unhealthyBackend2(backend called) -> unhealthyBackend3(backend called) ->`http://bad-url-6969.com` (also called)\n ")

		sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
		observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
		require.NoError(t, err)

		require.Equal(t, 500, observedCode)
		require.JSONEq(t, string(observedResp), expectedResp)

		// Wait a moment to ensure all requests are processed
		time.Sleep(100 * time.Millisecond)

		// The health-aware load balancing strategy should have tried all unhealthy backends
		// because the healthiness timeout is expired potentially making the unhealthiness marker seem stale.
		expectations.unhealthyBackend1++
		expectations.unhealthyBackend2++
		expectations.unhealthyBackend3++

		assertExpectations(t, expectations)
	})

	// fourth request
	// expectation:
	// again, all of the backends should be seen as unhealthy and be ignored
	t.Run("Fourth request", func(t *testing.T) {
		fmt.Println("\t\t- Request should go through unhealthyBackend1(backend skipped) -> unhealthyBackend2(backend skipped) -> unhealthyBackend3(backend skipped) ->`http://bad-url-6969.com` (also skipped)\n ")

		sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
		observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
		require.NoError(t, err)

		require.Equal(t, 500, observedCode)
		require.JSONEq(t, string(observedResp), expectedResp)

		// these backends should stay the same as before as they shouldn't have been touched
		// because the load balancing strategy should have seen them already marked as unhealthy within the unhealthiness timeout
		expectations.unhealthyBackend1 += 0
		expectations.unhealthyBackend2 += 0
		expectations.unhealthyBackend3 += 0
	})
}

func TestInteropValidation_AgreementStrategy(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	conflictResp := fmt.Sprintf(errResTmpl, -32000, interopErrors.ErrConflict.Error())
	expectedConflict := fmt.Sprintf(errResTmpl, -320600, interopErrors.ErrConflict.Error())

	type respDetails struct {
		code         int
		jsonResponse []byte
	}
	type testCase struct {
		name         string
		minResponses int
		// handlers describes each validating backend's response.
		handlers     []http.HandlerFunc
		expectedResp respDetails
	}

	cases := []testCase{
		{
			name:         "all valid accepts",
			minResponses: 2,
			handlers: []http.HandlerFunc{
				SingleResponseHandler(200, dummyHealthyRes),
				SingleResponseHandler(200, dummyHealthyRes),
				SingleResponseHandler(200, dummyHealthyRes),
			},
			expectedResp: respDetails{code: 200, jsonResponse: []byte(dummyHealthyRes)},
		},
		{
			name:         "all invalid rejects with real error",
			minResponses: 2,
			handlers: []http.HandlerFunc{
				SingleResponseHandler(409, conflictResp),
				SingleResponseHandler(409, conflictResp),
				SingleResponseHandler(409, conflictResp),
			},
			expectedResp: respDetails{code: 409, jsonResponse: []byte(expectedConflict)},
		},
		{
			name:         "disagreement rejects",
			minResponses: 2,
			handlers: []http.HandlerFunc{
				SingleResponseHandler(200, dummyHealthyRes),
				SingleResponseHandler(409, conflictResp),
				SingleResponseHandler(409, conflictResp),
			},
			expectedResp: respDetails{code: 409, jsonResponse: []byte(expectedConflict)},
		},
		{
			name:         "below quorum fails closed",
			minResponses: 2,
			handlers: []http.HandlerFunc{
				SingleResponseHandler(200, dummyHealthyRes),
				SingleResponseHandler(500, fmt.Sprintf(errResTmpl, -32000, "boom")),
				SingleResponseHandler(500, fmt.Sprintf(errResTmpl, -32000, "boom")),
			},
			expectedResp: respDetails{code: 500, jsonResponse: nil},
		},
	}

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt
	config.InteropValidationConfig.Strategy = proxyd.AgreementStrategy

	fakeInteropReqParams, err := convertTxToReqParams(fakeTxBuilder())
	require.NoError(t, err)

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			urls := make([]string, 0, len(c.handlers))
			for _, h := range c.handlers {
				b := NewMockBackend(h)
				defer b.Close()
				urls = append(urls, b.URL())
			}

			config.InteropValidationConfig.Urls = urls
			config.InteropValidationConfig.MinResponses = c.minResponses

			_, shutdown, err := proxyd.Start(config)
			require.NoError(t, err)
			defer shutdown()

			client := NewProxydClient("http://127.0.0.1:8545")
			sendRawTransaction := makeSendRawTransaction(fakeInteropReqParams)
			observedResp, observedCode, err := client.SendRequest(sendRawTransaction)
			require.NoError(t, err)

			require.Equal(t, c.expectedResp.code, observedCode, "response observed: %s", string(observedResp))
			if c.expectedResp.jsonResponse != nil {
				RequireEqualJSON(t, c.expectedResp.jsonResponse, observedResp)
			}
		})
	}
}

func TestInteropValidation_AgreementMinResponsesConfig(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	v1 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer v1.Close()
	v2 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer v2.Close()
	urls := []string{v1.URL(), v2.URL()}

	t.Run("MinResponses defaults to len(urls)", func(t *testing.T) {
		config := ReadConfig("interop_validation")
		config.SenderRateLimit.Limit = math.MaxInt
		config.InteropValidationConfig.Strategy = proxyd.AgreementStrategy
		config.InteropValidationConfig.Urls = urls
		config.InteropValidationConfig.MinResponses = 0

		_, shutdown, err := proxyd.Start(config)
		require.NoError(t, err)
		defer shutdown()

		require.Equal(t, len(urls), config.InteropValidationConfig.MinResponses)
	})

	t.Run("MinResponses above len(urls) rejected", func(t *testing.T) {
		config := ReadConfig("interop_validation")
		config.SenderRateLimit.Limit = math.MaxInt
		config.InteropValidationConfig.Strategy = proxyd.AgreementStrategy
		config.InteropValidationConfig.Urls = urls
		config.InteropValidationConfig.MinResponses = len(urls) + 1

		_, shutdown, err := proxyd.Start(config)
		if shutdown != nil {
			defer shutdown()
		}
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid interop validation min_responses")
	})

	t.Run("MinResponses below one rejected", func(t *testing.T) {
		config := ReadConfig("interop_validation")
		config.SenderRateLimit.Limit = math.MaxInt
		config.InteropValidationConfig.Strategy = proxyd.AgreementStrategy
		config.InteropValidationConfig.Urls = urls
		config.InteropValidationConfig.MinResponses = -1

		_, shutdown, err := proxyd.Start(config)
		if shutdown != nil {
			defer shutdown()
		}
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid interop validation min_responses")
	})
}

// TestInteropValidation_DefaultStrategyIsAgreement asserts that leaving the
// strategy unset resolves to the agreement strategy (the safest default).
func TestInteropValidation_DefaultStrategyIsAgreement(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	v1 := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer v1.Close()

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt
	config.InteropValidationConfig.Strategy = proxyd.EmptyStrategy
	config.InteropValidationConfig.Urls = []string{v1.URL()}

	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	defer shutdown()

	require.Equal(t, proxyd.AgreementStrategy, config.InteropValidationConfig.Strategy)
}

// TestInteropValidation_FailClosedWithNoUrls asserts the fail-closed posture
// when zero interop-filter urls are configured: proxyd starts successfully and
// serves non-interop traffic, but every interop executing-message transaction is
// rejected at runtime rather than forwarded.
func TestInteropValidation_FailClosedWithNoUrls(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt
	config.InteropValidationConfig.Strategy = proxyd.AgreementStrategy
	config.InteropValidationConfig.Urls = nil

	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err, "proxyd must start with zero interop-filter urls")
	defer shutdown()

	client := NewProxydClient("http://127.0.0.1:8545")

	nonInteropReqParams, err := convertTxToReqParams(fakeTxBuilder(func(tx *types.AccessListTx) {
		tx.AccessList = nil
	}))
	require.NoError(t, err)
	_, observedCode, err := client.SendRequest(makeSendRawTransaction(nonInteropReqParams))
	require.NoError(t, err)
	require.Equal(t, 200, observedCode, "non-interop tx must be forwarded normally")
	require.Equal(t, 1, len(goodBackend.requests), "non-interop tx must reach the backend")

	interopReqParams, err := convertTxToReqParams(fakeTxBuilder())
	require.NoError(t, err)
	observedResp, _, err := client.SendRequest(makeSendRawTransaction(interopReqParams))
	require.NoError(t, err)
	require.Contains(t, string(observedResp), interopErrors.ErrNoRPCSource.Error(),
		"interop tx must be rejected fail-closed when no interop-filter urls are configured")
	require.Equal(t, 1, len(goodBackend.requests), "rejected interop tx must not be forwarded to the backend")
}

// With no limit configured, proxyd forwards at most 192 access-list keys: 64 accesses of up to
// three keys, the per-transaction limit op-reth and op-interop-filter apply.
func TestInteropValidation_DefaultAccessListSizeLimit(t *testing.T) {
	goodBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer goodBackend.Close()
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL()))

	validatingBackend := NewMockBackend(SingleResponseHandler(200, dummyHealthyRes))
	defer validatingBackend.Close()

	config := ReadConfig("interop_validation")
	config.SenderRateLimit.Limit = math.MaxInt
	config.InteropValidationConfig.AccessListSizeLimit = 0
	config.InteropValidationConfig.Urls = []string{validatingBackend.URL()}

	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	defer shutdown()
	client := NewProxydClient("http://127.0.0.1:8545")

	send := func(keys int) (int, string) {
		tx := fakeTxBuilder(func(tx *types.AccessListTx) {
			access := tx.AccessList[0].StorageKeys // one valid access: lookup + checksum
			var storageKeys []common.Hash
			for len(storageKeys) < keys {
				storageKeys = append(storageKeys, access...)
			}
			tx.AccessList[0].StorageKeys = storageKeys[:keys]
		})
		params, err := convertTxToReqParams(tx)
		require.NoError(t, err)
		resp, code, err := client.SendRequest(makeSendRawTransaction(params))
		require.NoError(t, err)
		return code, string(resp)
	}

	code, _ := send(192)
	require.Equal(t, 200, code)

	code, resp := send(194)
	require.Equal(t, 413, code)
	require.Contains(t, resp, "access list out of bounds")
}
