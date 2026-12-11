package proxyd

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRPCCacheImmutableRPCs(t *testing.T) {
	ctx := context.Background()

	cache := newRPCCache(newMemoryCache(0, 0, 0))
	ID := []byte(strconv.Itoa(1))

	rpcs := []struct {
		req  *RPCReq
		res  *RPCRes
		name string
	}{
		{
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_chainId",
				ID:      ID,
			},
			res: &RPCRes{
				JSONRPC: "2.0",
				Result:  "0xff",
				ID:      ID,
			},
			name: "eth_chainId",
		},
		{
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "net_version",
				ID:      ID,
			},
			res: &RPCRes{
				JSONRPC: "2.0",
				Result:  "9999",
				ID:      ID,
			},
			name: "net_version",
		},
		{
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_getBlockTransactionCountByHash",
				Params:  mustMarshalJSON([]string{"0xb903239f8543d04b5dc1ba6579132b143087c68db1b2168786408fcbce568238"}),
				ID:      ID,
			},
			res: &RPCRes{
				JSONRPC: "2.0",
				Result:  `{"eth_getBlockTransactionCountByHash":"!"}`,
				ID:      ID,
			},
			name: "eth_getBlockTransactionCountByHash",
		},
		{
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_getUncleCountByBlockHash",
				Params:  mustMarshalJSON([]string{"0xb903239f8543d04b5dc1ba6579132b143087c68db1b2168786408fcbce568238"}),
				ID:      ID,
			},
			res: &RPCRes{
				JSONRPC: "2.0",
				Result:  `{"eth_getUncleCountByBlockHash":"!"}`,
				ID:      ID,
			},
			name: "eth_getUncleCountByBlockHash",
		},
		{
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_getBlockByHash",
				Params:  mustMarshalJSON([]string{"0xc6ef2fc5426d6ad6fd9e2a26abeab0aa2411b7ab17f30a99d3cb96aed1d1055b", "false"}),
				ID:      ID,
			},
			res: &RPCRes{
				JSONRPC: "2.0",
				Result:  `{"eth_getBlockByHash":"!"}`,
				ID:      ID,
			},
			name: "eth_getBlockByHash",
		},
		{
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_getUncleByBlockHashAndIndex",
				Params:  mustMarshalJSON([]string{"0xb903239f8543d04b5dc1ba6579132b143087c68db1b2168786408fcbce568238", "0x90"}),
				ID:      ID,
			},
			res: &RPCRes{
				JSONRPC: "2.0",
				Result:  `{"eth_getUncleByBlockHashAndIndex":"!"}`,
				ID:      ID,
			},
			name: "eth_getUncleByBlockHashAndIndex",
		},
		{
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "debug_getRawReceipts",
				Params:  mustMarshalJSON([]string{"0xc6ef2fc5426d6ad6fd9e2a26abeab0aa2411b7ab17f30a99d3cb96aed1d1055b"}),
				ID:      ID,
			},
			res: &RPCRes{
				JSONRPC: "2.0",
				Result:  []interface{}{"a"},
				ID:      ID,
			},
			name: "debug_getRawReceipts",
		},
	}

	for _, rpc := range rpcs {
		t.Run(rpc.name, func(t *testing.T) {
			err := cache.PutRPC(ctx, rpc.req, rpc.res)
			require.NoError(t, err)

			cachedRes, err := cache.GetRPC(ctx, rpc.req)
			require.NoError(t, err)
			require.Equal(t, rpc.res, cachedRes)
		})
	}
}

func TestRPCCacheUnsupportedMethod(t *testing.T) {
	ctx := context.Background()

	cache := newRPCCache(newMemoryCache(0, 0, 0))
	ID := []byte(strconv.Itoa(1))

	rpcs := []struct {
		req  *RPCReq
		name string
	}{
		{
			name: "eth_syncing",
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_syncing",
				ID:      ID,
			},
		},
		{
			name: "eth_blockNumber",
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_blockNumber",
				ID:      ID,
			},
		},
		{
			name: "eth_getBlockByNumber",
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_getBlockByNumber",
				ID:      ID,
			},
		},
		{
			name: "eth_getBlockRange",
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_getBlockRange",
				ID:      ID,
			},
		},
		{
			name: "eth_gasPrice",
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_gasPrice",
				ID:      ID,
			},
		},
		{
			name: "eth_call",
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "eth_call",
				ID:      ID,
			},
		},
		{
			req: &RPCReq{
				JSONRPC: "2.0",
				Method:  "debug_getRawReceipts",
				Params:  mustMarshalJSON([]string{"0x100"}),
				ID:      ID,
			},
			name: "debug_getRawReceipts",
		},
	}

	for _, rpc := range rpcs {
		t.Run(rpc.name, func(t *testing.T) {
			fakeval := mustMarshalJSON([]string{rpc.name})
			err := cache.PutRPC(ctx, rpc.req, &RPCRes{Result: fakeval})
			require.NoError(t, err)

			cachedRes, err := cache.GetRPC(ctx, rpc.req)
			require.NoError(t, err)
			require.Nil(t, cachedRes)
		})
	}

}

type errorCache struct{}

func (c *errorCache) Get(ctx context.Context, key string) (string, error) {
	return "", errors.New("test error")
}

func (c *errorCache) Put(ctx context.Context, key string, value string) error {
	return errors.New("test error")
}

func TestFallbackCache(t *testing.T) {
	ctx := context.Background()

	memoryCache := newMemoryCache(0, 0, 0)

	success := []Cache{
		newFallbackCache(memoryCache, memoryCache),
		newFallbackCache(memoryCache, &errorCache{}),
		newFallbackCache(&errorCache{}, memoryCache),
	}

	fail := []Cache{
		newFallbackCache(&errorCache{}, &errorCache{}),
	}

	for i, cache := range success {
		t.Run("success", func(t *testing.T) {
			err := cache.Put(ctx, "foo", fmt.Sprintf("bar%d", i))
			require.NoError(t, err)

			val, err := cache.Get(ctx, "foo")
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("bar%d", i), val)
		})
	}

	for _, cache := range fail {
		t.Run("fail", func(t *testing.T) {
			val, err := cache.Get(ctx, "foo")
			require.Error(t, err)
			require.Empty(t, val)

			err = cache.Put(ctx, "foo", "baz")
			require.Error(t, err)
		})
	}
}

func TestMemoryCacheByteBudget(t *testing.T) {
	ctx := context.Background()
	value := strings.Repeat("x", 1000)
	entrySize := int64(len("k0")+len(value)) + memoryCacheEntryOverhead
	c := newMemoryCache(3*entrySize, 0, time.Hour)

	for i := 0; i < 3; i++ {
		require.NoError(t, c.Put(ctx, fmt.Sprintf("k%d", i), value))
	}
	require.Equal(t, 3*entrySize, c.size)

	// k0 becomes most recently used, so k1 is evicted next.
	val, err := c.Get(ctx, "k0")
	require.NoError(t, err)
	require.Equal(t, value, val)

	require.NoError(t, c.Put(ctx, "k3", value))
	require.LessOrEqual(t, c.size, c.maxBytes)
	require.Len(t, c.items, 3)

	val, err = c.Get(ctx, "k1")
	require.NoError(t, err)
	require.Empty(t, val)
	for _, k := range []string{"k0", "k2", "k3"} {
		val, err = c.Get(ctx, k)
		require.NoError(t, err)
		require.Equal(t, value, val, k)
	}

	// Overwriting a key does not double count it.
	require.NoError(t, c.Put(ctx, "k3", value))
	require.Equal(t, 3*entrySize, c.size)
}

func TestMemoryCacheSkipsOversizedEntries(t *testing.T) {
	ctx := context.Background()
	c := newMemoryCache(1<<20, 1024, time.Hour)

	require.NoError(t, c.Put(ctx, "small", "v1"))
	require.NoError(t, c.Put(ctx, "big", strings.Repeat("x", 1024)))
	val, err := c.Get(ctx, "big")
	require.NoError(t, err)
	require.Empty(t, val)

	// An oversized write replacing an existing key drops the stale value.
	require.NoError(t, c.Put(ctx, "small", strings.Repeat("x", 1024)))
	val, err = c.Get(ctx, "small")
	require.NoError(t, err)
	require.Empty(t, val)
	require.Zero(t, c.size)
	require.Empty(t, c.items)
}

func TestMemoryCacheTTL(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	c := newMemoryCache(0, 0, time.Minute)
	c.now = func() time.Time { return now }

	require.NoError(t, c.Put(ctx, "a", "1"))
	now = now.Add(30 * time.Second)
	require.NoError(t, c.Put(ctx, "b", "2"))

	val, err := c.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, "1", val)

	// Reads don't extend the TTL.
	now = now.Add(31 * time.Second)
	val, err = c.Get(ctx, "a")
	require.NoError(t, err)
	require.Empty(t, val)
	val, err = c.Get(ctx, "b")
	require.NoError(t, err)
	require.Equal(t, "2", val)

	// Writes evict expired entries from the cold end without a read.
	now = now.Add(time.Minute)
	require.NoError(t, c.Put(ctx, "c", "3"))
	require.Len(t, c.items, 1)
	val, err = c.Get(ctx, "c")
	require.NoError(t, err)
	require.Equal(t, "3", val)
}

func TestNewMemoryCacheDefaults(t *testing.T) {
	c := newMemoryCache(0, 0, 0)
	require.EqualValues(t, defaultMemoryCacheMaxBytes, c.maxBytes)
	require.EqualValues(t, defaultMemoryCacheMaxEntryBytes, c.maxEntryBytes)
	require.Equal(t, defaultCacheTtl, c.ttl)

	c = newMemoryCache(100, 1000, time.Second)
	require.EqualValues(t, 100, c.maxEntryBytes)
}

func TestBackendDefaultMaxResponseSize(t *testing.T) {
	b := NewBackend("test", "http://localhost", "", nil)
	require.EqualValues(t, defaultMaxResponseSize, b.maxResponseSize)
}
