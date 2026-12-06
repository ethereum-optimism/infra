package integration_tests

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"strconv"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/ethereum-optimism/infra/proxyd"
	ms "github.com/ethereum-optimism/infra/proxyd/tools/mockserver/handler"
	"github.com/stretchr/testify/require"
)

var escapedSurrogate = regexp.MustCompile(`\\u[dD][89a-fA-F]`)

// rethKeepsID reports whether op-reth answers a batch element carrying this raw id.
func rethKeepsID(id json.RawMessage, present bool) bool {
	if !present {
		return false
	}
	switch {
	case string(id) == "null":
		return true
	case len(id) > 0 && id[0] == '"':
		return !escapedSurrogate.Match(id)
	default:
		_, err := strconv.ParseUint(string(id), 10, 64)
		return err == nil
	}
}

type rethLikeStats struct {
	droppedElems atomic.Int32 // batch elements dropped because of their id
	parseErrors  atomic.Int32 // batches answered with a single -32700 object
}

// rethLikeHandler mimics op-reth v2.9.0 batch handling: a body with invalid UTF-8 gets a
// single -32700 object, elements with an id reth cannot parse are silently omitted, and a
// batch with nothing left is answered with `null`.
func rethLikeHandler(h *ms.MockedHandler, stats *rethLikeStats) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			panic(err)
		}
		if proxyd.IsBatch(body) {
			if !utf8.Valid(body) {
				stats.parseErrors.Add(1)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`))
				return
			}
			var elems []json.RawMessage
			if err := json.Unmarshal(body, &elems); err != nil {
				panic(err)
			}
			kept := make([]json.RawMessage, 0, len(elems))
			for _, e := range elems {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(e, &fields); err != nil {
					panic(err)
				}
				id, ok := fields["id"]
				if !rethKeepsID(id, ok) {
					stats.droppedElems.Add(1)
					continue
				}
				kept = append(kept, e)
			}
			if len(kept) == 0 {
				_, _ = w.Write([]byte(`null`))
				return
			}
			if body, err = json.Marshal(kept); err != nil {
				panic(err)
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.Handler(w, r)
	}
}

func TestShortBatchResponseKeepsBackendsHealthy(t *testing.T) {
	dir, err := os.Getwd()
	require.NoError(t, err)
	responses := path.Join(dir, "testdata/block_height_zero_and_network_errors_responses.yaml")

	stats := &rethLikeStats{}
	nodes := make([]*MockBackend, 2)
	for i := range nodes {
		h := &ms.MockedHandler{Autoload: true, AutoloadFile: responses}
		// the fixture's eth_chainId entry is not valid JSON
		h.AddOverride(&ms.MethodTemplate{Method: "eth_chainId", Response: `{"jsonrpc":"2.0","id":1,"result":"0x1"}`})
		h.AddOverride(&ms.MethodTemplate{Method: "eth_getBalance", Response: `{"jsonrpc":"2.0","id":1,"result":"0x0"}`})
		h.AddOverride(&ms.MethodTemplate{Method: "eth_getTransactionCount", Response: `{"jsonrpc":"2.0","id":1,"result":"0x0"}`})
		nodes[i] = NewMockBackend(rethLikeHandler(h, stats))
		defer nodes[i].Close()
	}
	require.NoError(t, os.Setenv("NODE1_URL", nodes[0].URL()))
	require.NoError(t, os.Setenv("NODE2_URL", nodes[1].URL()))

	svr, shutdown, err := proxyd.Start(ReadConfig("short_batch_response"))
	require.NoError(t, err)
	defer shutdown()
	client := NewProxydClient("http://127.0.0.1:8545")
	bg := svr.BackendGroups["node"]

	ctx := context.Background()
	pollConsensus := func() {
		for _, be := range bg.Backends {
			bg.Consensus.UpdateBackend(ctx, be)
		}
		bg.Consensus.UpdateBackendGroupConsensus(ctx)
	}
	requireHealthy := func() {
		for _, be := range bg.Backends {
			require.True(t, be.IsHealthy(), be.Name)
			require.Zero(t, be.ErrorRate(), be.Name)
		}
	}
	const addr = "0x6Da0a857F0A47c0d05ff0f20ef8345dCa56e766e"
	clientBatch := func(thirdID string) []byte {
		return []byte(`[` +
			`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["` + addr + `","latest"]},` +
			`{"jsonrpc":"2.0","id":2,"method":"eth_getTransactionCount","params":["` + addr + `","latest"]},` +
			`{"jsonrpc":"2.0","id":` + thirdID + `,"method":"eth_getBlockByNumber","params":["latest",false]}]`)
	}
	type batchRes struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	sendBatch := func(body []byte) []batchRes {
		res, code, err := client.SendRequest(body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code, string(res))
		var out []batchRes
		require.NoError(t, json.Unmarshal(res, &out), string(res))
		return out
	}

	pollConsensus()
	require.Len(t, bg.Consensus.GetConsensusGroup(), 2)
	_, code, err := client.SendRPC("eth_chainId", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code)

	// Ids op-reth accepts are forwarded and served.
	for _, id := range []string{"3", "0", `"abc"`, "null"} {
		out := sendBatch(clientBatch(id))
		require.Len(t, out, 3, id)
		for _, r := range out {
			require.Nil(t, r.Error, id)
			require.NotEmpty(t, r.Result, id)
		}
		require.JSONEq(t, id, string(out[2].ID))
	}

	// Phase 1: ids op-reth would drop are answered by proxyd and never forwarded.
	invalidIDs := []string{"-2", "-0", "true", "false", "1.5", "1e3", "18446744073709551616"}
	for i := 0; i < 10; i++ {
		for _, id := range invalidIDs {
			out := sendBatch(clientBatch(id))
			require.Len(t, out, 3, id)
			require.JSONEq(t, "1", string(out[0].ID))
			require.JSONEq(t, `"0x0"`, string(out[0].Result))
			require.JSONEq(t, "2", string(out[1].ID))
			require.JSONEq(t, `"0x0"`, string(out[1].Result))
			require.NotNil(t, out[2].Error, id)
			require.Equal(t, -32600, out[2].Error.Code, id)
			require.Equal(t, "invalid ID", out[2].Error.Message, id)
		}
	}
	require.Zero(t, stats.droppedElems.Load(), "a backend received an element with an id it cannot parse")
	requireHealthy()

	// Phase 2: a batch the backend rejects as a whole (-32700) is tried once per backend
	// and leaves the backends healthy.
	badUTF8 := []byte(`[` +
		`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["` + addr + `","latest"]},` +
		`{"jsonrpc":"2.0","id":2,"method":"eth_chainId","params":["` + "\xff\xfe" + `"]}]`)
	const phase2 = 50
	for i := 0; i < phase2; i++ {
		out := sendBatch(badUTF8)
		require.Len(t, out, 2)
		for j, r := range out {
			require.JSONEq(t, strconv.Itoa(j+1), string(r.ID))
			require.NotNil(t, r.Error)
		}
	}
	require.Equal(t, int32(phase2*len(nodes)), stats.parseErrors.Load(), "each rejected batch must reach each backend once")
	requireHealthy()

	pollConsensus()
	for _, be := range bg.Backends {
		require.False(t, bg.Consensus.IsBanned(be), "%s should not be banned", be.Name)
	}
	require.Len(t, bg.Consensus.GetConsensusGroup(), 2)
	res, code, err := client.SendRPC("eth_chainId", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code, string(res))
}
