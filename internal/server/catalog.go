package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/config"
	"github.com/Jayvinz/simple-llm-router/internal/keypool"
	"github.com/Jayvinz/simple-llm-router/internal/store"
	"github.com/Jayvinz/simple-llm-router/internal/upstream"
)

// Catalog 从上游拉模型目录并落库；失败不阻塞服务。
type Catalog struct {
	store    *store.Store
	pool     *keypool.Pool
	client   *upstream.Client
	endpoint string
	ttft     time.Duration
	identity map[string]string // 客户端身份头（含 UA），与转发路径保持一致

	mu        sync.Mutex
	lastError string
	lastSync  float64
}

// NewCatalog 造一个目录同步器。
func NewCatalog(st *store.Store, pool *keypool.Pool, client *upstream.Client,
	endpoint string, ttft time.Duration, identity map[string]string) *Catalog {
	if len(identity) == 0 {
		identity = map[string]string{"User-Agent": config.UserAgent}
	}
	return &Catalog{store: st, pool: pool, client: client, endpoint: endpoint,
		ttft: ttft, identity: identity}
}

// Sync 同步模型目录。key 为空时从 key 池里挑一个可用 key。
//
// 池子空（服务端没配 key）时这里拉到东西才奇怪，所以静默返回 0，不打扰
// 用户 —— 真正影响可用性的是 /v1 请求，那里会明确报 503。
func (c *Catalog) Sync(key string) (int, string) {
	k := key
	if k == "" && c.pool != nil {
		if e := c.pool.Pick("", nil); e != nil {
			k = e.Key
		}
	}
	if k == "" {
		c.setError("no key")
		return 0, "no key"
	}
	headers := map[string]string{
		"Authorization":   "Bearer " + k,
		"Accept":          "application/json",
		"Accept-Encoding": "identity",
	}
	// 目录请求也走同一套身份头：有的网关对 /models 也做客户端指纹校验，
	// 这里另起一套 UA 反而会显得前后不像同一个客户端。
	for name, value := range c.identity {
		headers[name] = value
	}
	resp, err := c.client.Do(context.Background(), "GET", c.endpoint, nil, headers)
	if err != nil {
		c.setError(err.Error())
		fmt.Fprintf(os.Stderr, "[proxy] 模型目录同步失败: %v\n", err)
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := c.client.ReadAll(resp.Body, c.ttft)
	if err != nil {
		c.setError(err.Error())
		fmt.Fprintf(os.Stderr, "[proxy] 模型目录读取失败: %v\n", err)
		return 0, err.Error()
	}
	if resp.Status < 200 || resp.Status >= 300 {
		msg := fmt.Sprintf("HTTP %d", resp.Status)
		c.setError(msg)
		return 0, msg
	}
	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		c.setError(err.Error())
		return 0, err.Error()
	}
	n := c.store.UpsertModels(payload.Data)
	c.mu.Lock()
	c.lastSync = float64(time.Now().UnixNano()) / 1e9
	c.lastError = ""
	c.mu.Unlock()
	return n, ""
}

// LastError 返回上一次同步的错误。
func (c *Catalog) LastError() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastError
}

func (c *Catalog) setError(msg string) {
	c.mu.Lock()
	c.lastError = msg
	c.mu.Unlock()
}
