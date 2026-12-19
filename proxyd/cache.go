package proxyd

import (
	"container/list"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/redis/go-redis/v9"
	"github.com/syndtr/goleveldb/leveldb/opt"

	"github.com/golang/snappy"
)

type Cache interface {
	Get(ctx context.Context, key string) (string, error)
	Put(ctx context.Context, key string, value string) error
}

const (
	defaultMemoryCacheMaxBytes      = 64 * opt.MiB
	defaultMemoryCacheMaxEntryBytes = 2 * opt.MiB
	// memoryCacheEntryOverhead approximates the per-entry bookkeeping cost so
	// that many tiny entries are still bounded by the byte budget.
	memoryCacheEntryOverhead = 128
)

type memoryCacheEntry struct {
	key       string
	value     string
	size      int64
	expiresAt time.Time
}

// cache is an in-memory LRU bounded by the total size of its entries rather
// than their count. Entries larger than maxEntryBytes are not stored, and
// entries expire ttl after they are written.
type cache struct {
	mu            sync.Mutex
	ll            *list.List
	items         map[string]*list.Element
	size          int64
	maxBytes      int64
	maxEntryBytes int64
	ttl           time.Duration
	now           func() time.Time
}

func newMemoryCache(maxBytes, maxEntryBytes int64, ttl time.Duration) *cache {
	if maxBytes <= 0 {
		maxBytes = defaultMemoryCacheMaxBytes
	}
	if maxEntryBytes <= 0 {
		maxEntryBytes = defaultMemoryCacheMaxEntryBytes
	}
	if maxEntryBytes > maxBytes {
		maxEntryBytes = maxBytes
	}
	if ttl <= 0 {
		ttl = defaultCacheTtl
	}
	return &cache{
		ll:            list.New(),
		items:         make(map[string]*list.Element),
		maxBytes:      maxBytes,
		maxEntryBytes: maxEntryBytes,
		ttl:           ttl,
		now:           time.Now,
	}
}

func (c *cache) Get(ctx context.Context, key string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	el, ok := c.items[key]
	if !ok {
		return "", nil
	}
	entry := el.Value.(*memoryCacheEntry)
	if !c.now().Before(entry.expiresAt) {
		c.removeElement(el)
		return "", nil
	}
	c.ll.MoveToFront(el)
	return entry.value, nil
}

func (c *cache) Put(ctx context.Context, key string, value string) error {
	size := int64(len(key)+len(value)) + memoryCacheEntryOverhead

	c.mu.Lock()
	defer c.mu.Unlock()

	// Remove any existing entry before the size check, so an oversized write
	// leaves no entry rather than a value older than the latest write. A miss
	// only costs a backend call, while keeping the old value would serve a
	// response that differs from what the backend last returned.
	if el, ok := c.items[key]; ok {
		c.removeElement(el)
	}
	if size > c.maxEntryBytes {
		RecordMemoryCacheOversized()
		return nil
	}

	now := c.now()
	c.items[key] = c.ll.PushFront(&memoryCacheEntry{
		key:       key,
		value:     value,
		size:      size,
		expiresAt: now.Add(c.ttl),
	})
	c.size += size

	for c.size > c.maxBytes {
		c.removeElement(c.ll.Back())
	}
	// Drop expired entries at the cold end so they don't hold memory until
	// the budget forces them out.
	for el := c.ll.Back(); el != nil && !now.Before(el.Value.(*memoryCacheEntry).expiresAt); el = c.ll.Back() {
		c.removeElement(el)
	}
	return nil
}

func (c *cache) removeElement(el *list.Element) {
	entry := c.ll.Remove(el).(*memoryCacheEntry)
	delete(c.items, entry.key)
	c.size -= entry.size
}

type fallbackCache struct {
	primaryCache   Cache
	secondaryCache Cache
}

func newFallbackCache(primaryCache Cache, secondaryCache Cache) *fallbackCache {
	return &fallbackCache{primaryCache: primaryCache, secondaryCache: secondaryCache}
}

func (c *fallbackCache) Get(ctx context.Context, key string) (string, error) {
	val, err := c.primaryCache.Get(ctx, key)
	if err != nil {
		return c.secondaryCache.Get(ctx, key)
	}
	return val, nil
}

func (c *fallbackCache) Put(ctx context.Context, key string, value string) error {
	err := c.primaryCache.Put(ctx, key, value)
	if err != nil {
		return c.secondaryCache.Put(ctx, key, value)
	}
	return nil
}

type redisCache struct {
	redisClient     redis.UniversalClient
	redisReadClient redis.UniversalClient
	prefix          string
	ttl             time.Duration
}

func newRedisCache(redisClient redis.UniversalClient, redisReadClient redis.UniversalClient, prefix string, ttl time.Duration) *redisCache {
	return &redisCache{redisClient, redisReadClient, prefix, ttl}
}

func (c *redisCache) namespaced(key string) string {
	if c.prefix == "" {
		return key
	}
	return strings.Join([]string{c.prefix, key}, ":")
}

func (c *redisCache) Get(ctx context.Context, key string) (string, error) {
	start := time.Now()
	val, err := c.redisReadClient.Get(ctx, c.namespaced(key)).Result()
	redisCacheDurationSumm.WithLabelValues("GET").Observe(float64(time.Since(start).Milliseconds()))

	if err == redis.Nil {
		return "", nil
	} else if err != nil {
		RecordRedisError("CacheGet")
		return "", err
	}
	return val, nil
}

func (c *redisCache) Put(ctx context.Context, key string, value string) error {
	start := time.Now()
	err := c.redisClient.SetEx(ctx, c.namespaced(key), value, c.ttl).Err()
	redisCacheDurationSumm.WithLabelValues("SETEX").Observe(float64(time.Since(start).Milliseconds()))

	if err != nil {
		RecordRedisError("CacheSet")
	}
	return err
}

type cacheWithCompression struct {
	cache Cache
}

func newCacheWithCompression(cache Cache) *cacheWithCompression {
	return &cacheWithCompression{cache}
}

func (c *cacheWithCompression) Get(ctx context.Context, key string) (string, error) {
	encodedVal, err := c.cache.Get(ctx, key)
	if err != nil {
		return "", err
	}
	if encodedVal == "" {
		return "", nil
	}
	val, err := snappy.Decode(nil, []byte(encodedVal))
	if err != nil {
		return "", err
	}
	return string(val), nil
}

func (c *cacheWithCompression) Put(ctx context.Context, key string, value string) error {
	encodedVal := snappy.Encode(nil, []byte(value))
	return c.cache.Put(ctx, key, string(encodedVal))
}

type RPCCache interface {
	GetRPC(ctx context.Context, req *RPCReq) (*RPCRes, error)
	PutRPC(ctx context.Context, req *RPCReq, res *RPCRes) error
}

type rpcCache struct {
	cache    Cache
	handlers map[string]RPCMethodHandler
}

func newRPCCache(cache Cache) RPCCache {
	staticHandler := &StaticMethodHandler{cache: cache}
	debugGetRawReceiptsHandler := &StaticMethodHandler{cache: cache,
		filterGet: func(req *RPCReq) bool {
			// cache only if the request is for a block hash

			var p []rpc.BlockNumberOrHash
			err := json.Unmarshal(req.Params, &p)
			if err != nil {
				return false
			}
			if len(p) != 1 {
				return false
			}
			return p[0].BlockHash != nil
		},
		filterPut: func(req *RPCReq, res *RPCRes) bool {
			// don't cache if response contains 0 receipts
			rawReceipts, ok := res.Result.([]interface{})
			if !ok {
				return false
			}
			return len(rawReceipts) > 0
		},
	}
	handlers := map[string]RPCMethodHandler{
		"eth_chainId":                           staticHandler,
		"net_version":                           staticHandler,
		"eth_getBlockTransactionCountByHash":    staticHandler,
		"eth_getUncleCountByBlockHash":          staticHandler,
		"eth_getBlockByHash":                    staticHandler,
		"eth_getTransactionByBlockHashAndIndex": staticHandler,
		"eth_getUncleByBlockHashAndIndex":       staticHandler,
		"debug_getRawReceipts":                  debugGetRawReceiptsHandler,
	}
	return &rpcCache{
		cache:    cache,
		handlers: handlers,
	}
}

func (c *rpcCache) GetRPC(ctx context.Context, req *RPCReq) (*RPCRes, error) {
	handler := c.handlers[req.Method]
	if handler == nil {
		return nil, nil
	}
	res, err := handler.GetRPCMethod(ctx, req)
	if err != nil {
		RecordCacheError(ctx, req.Method)
		return nil, err
	}
	if res == nil {
		RecordCacheMiss(ctx, req.Method)
	} else {
		RecordCacheHit(ctx, req.Method)
	}
	return res, nil
}

func (c *rpcCache) PutRPC(ctx context.Context, req *RPCReq, res *RPCRes) error {
	handler := c.handlers[req.Method]
	if handler == nil {
		return nil
	}
	return handler.PutRPCMethod(ctx, req, res)
}
