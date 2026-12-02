package integration_tests

import (
	"os"
	"testing"
	"time"

	"github.com/ethereum-optimism/infra/proxyd"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestWSRewriteRangeMissingParams(t *testing.T) {
	InitLogger()

	wsBackend := NewMockWSBackend(nil, func(conn *websocket.Conn, msgType int, data []byte) {}, nil)
	defer wsBackend.Close()
	httpBackend := NewMockBackend(BatchedResponseHandler(200, goodResponse))
	defer httpBackend.Close()

	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", httpBackend.URL()))
	config := ReadConfig("max_block_range")
	config.Server.WSPort = 8546
	config.WSBackendGroup = "main"
	config.WSMethodWhitelist = []string{"eth_getLogs", "eth_newFilter", "eth_chainId"}
	config.Backends["good"].WSURL = wsBackend.URL()

	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	defer shutdown()

	frames := []string{
		`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[]}`,
		`{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":null}`,
		`{"jsonrpc":"2.0","id":3,"method":"eth_newFilter","params":[]}`,
		`{"jsonrpc":"2.0","id":4,"method":"eth_getLogs","params":[null]}`,
	}
	for _, frame := range frames {
		received := make(chan []byte, 1)
		client, err := NewProxydWSClient("ws://127.0.0.1:8546", func(msgType int, data []byte) {
			received <- data
		}, nil)
		require.NoError(t, err)
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(frame)))
		select {
		case data := <-received:
			require.Contains(t, string(data), `"error"`, frame)
			require.Contains(t, string(data), "missing filter object", frame)
		case <-time.After(5 * time.Second):
			t.Fatalf("no reply to %s", frame)
		}
		client.HardClose()
	}

	received := make(chan []byte, 1)
	client, err := NewProxydWSClient("ws://127.0.0.1:8546", func(msgType int, data []byte) {
		received <- data
	}, nil)
	require.NoError(t, err)
	defer client.HardClose()
	require.NoError(t, client.WriteMessage(websocket.TextMessage,
		[]byte(`{"jsonrpc":"2.0","id":9,"method":"eth_chainId","params":[]}`)))
	select {
	case data := <-received:
		require.Contains(t, string(data), `"result"`)
	case <-time.After(5 * time.Second):
		t.Fatal("proxyd stopped answering after the malformed frames")
	}
}
