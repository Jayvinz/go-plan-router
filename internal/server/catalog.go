package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/config"
	"github.com/Jayvinz/simple-llm-router/internal/keypool"
	"github.com/Jayvinz/simple-llm-router/internal/store"
	"github.com/Jayvinz/simple-llm-router/internal/upstream"
	"github.com/Jayvinz/simple-llm-router/internal/usage"
)

// Catalog 从上游拉模型目录并落库；失败不阻塞服务。
type Catalog struct {
	store    *store.Store
	pool     *keypool.Pool
	client   *upstream.Client
	endpoint string
	ttft     time.Duration
	identity map[string]string // 客户端身份头（含 UA），与转发路径保持一致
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

// Pull 用指定 key 向上游请求一次模型目录。
//
// 只负责“拼身份头 + 发请求 + 读 body”，熔断、key 故障回报与解析由调用方
// 决定（/v1/models 与后台 Sync 的处置不同）。网络层失败或读 body 失败返回
// err，此时若响应头已到达 status 仍然有效。
func (c *Catalog) Pull(ctx context.Context, key string) (status int, data []byte, err error) {
	headers := map[string]string{
		"Authorization":   "Bearer " + key,
		"Accept":          "application/json",
		"Accept-Encoding": "identity",
	}
	// 目录请求也走同一套身份头：有的网关对 /models 也做客户端指纹校验，
	// 这里另起一套 UA 反而会显得前后不像同一个客户端。
	for name, value := range c.identity {
		headers[name] = value
	}
	resp, err := c.client.Do(ctx, "GET", c.endpoint, nil, headers)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err = c.client.ReadAll(resp.Body, c.ttft)
	return resp.Status, data, err
}

// parseModelList 解析 /models 响应体里的 data 数组。
func parseModelList(data []byte) ([]map[string]any, error) {
	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	return payload.Data, nil
}

// Sync 同步模型目录。key 为空时从 key 池里挑一个可用 key。
//
// 池子空（服务端没配 key）时这里拉到东西才奇怪，所以静默返回 0，不打扰
// 用户 —— 真正影响可用性的是 /v1 请求，那里会明确报 503。
func (c *Catalog) Sync(key string) (int, string) {
	k := key
	var entry *keypool.Entry
	if k == "" && c.pool != nil {
		if e := c.pool.Pick("", nil); e != nil {
			entry = e
			k = e.Key
		}
	}
	if k == "" {
		return 0, "no key"
	}
	status, data, err := c.Pull(context.Background(), k)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[proxy] 模型目录同步失败: %v\n", err)
		if entry != nil && c.pool != nil && status != 0 {
			c.pool.Report(entry, status, usage.ExtractError(data))
		}
		return 0, err.Error()
	}
	if entry != nil && c.pool != nil {
		c.pool.Report(entry, status, usage.ExtractError(data))
	}
	if status < 200 || status >= 300 {
		return 0, fmt.Sprintf("HTTP %d", status)
	}
	items, err := parseModelList(data)
	if err != nil {
		return 0, err.Error()
	}
	return c.store.UpsertModels(items), ""
}
