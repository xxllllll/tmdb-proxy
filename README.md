# tmdb-proxy

面向自建媒体库的单域名 TMDB 与 TheTVDB 反向代理与多级缓存服务，基于 Go 构建。适用于 MoviePilot、Emby、播放器及自建刮削脚本在受限网络或高频刮削场景下稳定访问元数据与海报资源。

## 核心特性

- **单域名聚合 TMDB 与 TheTVDB**：按路径前缀无冲突分流至 TMDB API（`/3/`、`/4/`）、TMDB 图片（`/t/p/`）、TVDB v4 API（`/v4/`）与 TVDB 图片（`/banners/`、`/tvdb-art/`）。
- **原生 HTTP/2 连接池与独立容错**：基于 Go `net/http` HTTP/2 多路复用，各上游独立配置令牌桶限流、幂等重试与三态断路器，单个上游波动不会牵连其他上游。
- **L1 SIEVE 内存 + L2 磁盘持久化缓存**：API 元数据采用 32 分片进程内 SIEVE 淘汰算法与本地磁盘原子文件持久化，重启后缓存不丢失；图片跳过进程内存直接落盘流式读取，由系统 Page Cache 承接热点。
- **极简静态容器镜像**：容器镜像基于 `scratch` 构建，仅包含静态二进制、CA 根证书与内嵌 `time/tzdata` 时区数据，总镜像体积约 7~8 MB。
- **压缩态存储与零解析转发**：API 上游响应直接以 `gzip` 原始字节存入缓存，不进行 JSON 反序列化，客户端支持 `gzip` 时零解压透传。
- **并发去重与条件刷新**：使用 `singleflight` 合并并发 miss，结合 stale-while-revalidate 与 `If-None-Match` / `If-Modified-Since` 条件回源（上游返回 `304` 原地续期）。
- **可观测性**：提供并行上游探活 `/healthz`、按 `provider` 分维度的 Prometheus `/metrics`，以及自动脱敏 `api_key` 的 JSON 结构化日志。

## 路由映射

所有上游共享同一个入口域名，按路径前缀分流：

| 请求路径前缀 | 目标上游 | 类型 | 说明 |
| :--- | :--- | :--- | :--- |
| `/3/*`、`/4/*` | `https://api.themoviedb.org` | TMDB API | 支持 `api_key` 查询参数与 `Authorization: Bearer` 鉴权 |
| `/t/p/*` | `https://image.tmdb.org` | TMDB 图片 | 仅落盘 L2 缓存，仅 `200` 响应输出 `immutable` |
| `/v4/*` | `https://api4.thetvdb.com` | TVDB v4 API | 透传 `POST /v4/login` 及 `Authorization: Bearer` 请求头 |
| `/banners/*` | `https://artworks.thetvdb.com`（`404` 自动回退 `https://www.thetvdb.com`） | TVDB 图片 | 兼容新版与旧版图片路径，两者均 `404` 时短时负缓存 |
| `/tvdb-art/*` | `https://artworks.thetvdb.com`（转发前剥离 `/tvdb-art`） | TVDB 图片兜底 | 用于访问非 `/banners/` 前缀的 TVDB 图片资源 |
| `/` | 本地服务 | 存活检查 | 返回服务名称、状态与已启用上游列表 |
| `/healthz` | 并行探测 TMDB API 与 TVDB API | 健康检查 | 全部可达返回 `200`，任一不可达返回 `503` |
| `/metrics` | 本地服务 | 指标端点 | Prometheus 文本格式（0.0.4） |

未匹配上述前缀的路径返回 `404`。

## 快速部署

### Docker Compose

1. 准备 `compose.yaml` 并挂载持久化缓存目录（参考仓库根目录的 `compose.yaml`）：

```yaml
services:
  tmdb-proxy:
    image: ghcr.io/xxllllll/tmdb-proxy:latest
    container_name: tmdb-proxy
    restart: unless-stopped
    ports:
      - "3000:3000"
    volumes:
      - ./data/cache:/data/cache
    environment:
      TZ: Asia/Shanghai
      CACHE_MEM_MAX_MB: 256
      CACHE_DISK_MAX_GB: 10
      CACHE_SHARE_PUBLIC: "true"
```

2. 启动容器：

```bash
docker compose up -d
```

### 本地源码运行

要求 Go 1.26 及以上版本：

```bash
CACHE_DIR=./data/cache go run ./cmd/proxy
```

### 前置反向代理建议（Traefik / Nginx）

- **压缩策略**：本服务已对 API 响应维护 `gzip` 压缩态并按客户端 `Accept-Encoding` 透传；图片本身为已压缩格式（JPEG / WebP / PNG）。前置反向代理无需对 `/t/p/*`、`/banners/*`、`/tvdb-art/*` 启用压缩。
- **缓存头策略**：本服务仅对 `200` 图片响应输出 `Cache-Control: public, max-age=..., immutable`，不对 `404` 或错误响应加 `immutable`。前置反向代理无需再用中间件强行覆盖图片 `Cache-Control`。
- **内网协议（`h2c`）**：本服务监听端口同时支持 HTTP/1.1 与明文 HTTP/2（`h2c`）；使用 Traefik 时可在服务标签中配置 `traefik.http.services.<svc>.loadbalancer.server.scheme=h2c`，实现前置反代与容器间的单连接多路复用。

## 客户端接入与验收

### MoviePilot

在 MoviePilot 配置中将 TMDB API 与图片域名指向本服务域名，并把该域名加入安全图片域名列表（`SECURITY_IMAGE_DOMAINS`）：

```env
TMDB_API_DOMAIN=tmdb.example.com
TMDB_IMAGE_DOMAIN=tmdb.example.com
```

### 常用验收命令

将 `https://tmdb.example.com` 替换为实际入口地址：

```bash
# 1. 存活与上游连通性探活
curl -sS https://tmdb.example.com/
curl -sS https://tmdb.example.com/healthz

# 2. TMDB API（第一次 MISS，第二次 HIT）
curl -sS -D- -o /dev/null 'https://tmdb.example.com/3/configuration?api_key=<YOUR_TMDB_API_KEY>'
curl -sS -D- -o /dev/null 'https://tmdb.example.com/3/configuration?api_key=<YOUR_TMDB_API_KEY>'

# 3. TMDB 图片（第二次应命中磁盘缓存 X-Cache: HIT-DISK）
curl -sS -D- -o /dev/null 'https://tmdb.example.com/t/p/original/aWTfsoyRQNKxvI2EOLOEPKyxDqr.jpg'
curl -sS -D- -o /dev/null 'https://tmdb.example.com/t/p/original/aWTfsoyRQNKxvI2EOLOEPKyxDqr.jpg'

# 4. TVDB v4 登录（POST /v4/login 必须透传不缓存，X-Cache: BYPASS）与查询
TOKEN=$(curl -sS -X POST https://tmdb.example.com/v4/login \
  -H 'Content-Type: application/json' \
  -d '{"apikey":"<YOUR_TVDB_API_KEY>"}' | jq -r '.data.token')
curl -sS -D- -o /dev/null -H "Authorization: Bearer ${TOKEN}" \
  'https://tmdb.example.com/v4/series/75897'

# 5. Prometheus 指标
curl -sS https://tmdb.example.com/metrics
```

## 缓存与容错机制

### 分层 TTL

| 资源类别 | 适用范围 | 默认 Fresh TTL | 默认 Stale TTL | 存储位置 |
| :--- | :--- | :--- | :--- | :--- |
| 静态图片 | `/t/p/*`、`/banners/*`、`/tvdb-art/*` | `720h`（30 天） | `720h`（30 天） | 仅 L2 磁盘 |
| 常规 API 详情与配置 | 默认所有可缓存 `/3/*`、`/4/*`、`/v4/*` `GET` 请求 | `1h` | `24h` | L1 内存 + L2 磁盘 |
| 高频变动列表与搜索 | `/3/search/*`、`/3/trending/*`、`/3/discover/*`、`/3/changes`、`*/changes`、`/3/movie/now_playing`、`/3/movie/upcoming`、`/3/tv/airing_today`、`/3/tv/on_the_air`、`/v4/search*`、`/v4/updates*` | `30m` | `2h` | L1 内存 + L2 磁盘 |
| `404` 负缓存 | 可缓存路径返回的 `404` 响应 | `5m` | 无 | 仅 L1 内存 |

### 跳过缓存的请求

以下请求始终直接透传上游（`X-Cache: BYPASS`），不读取也不写入缓存：

- 所有非 `GET` 的 API 请求（如 `POST /v4/login`），以及非 `GET`/`HEAD` 的图片请求。
- 账号与私有路径：`/3/account*`、`/4/account*`、`/3/authentication*`、`/4/auth*`、`/3/guest_session*`、`/4/list*`、`/v4/login`、`/v4/user*`、`/v4/favorites*`。
- 上游响应带 `Cache-Control: private` 或 `no-store` 的结果。
- 除 `200` 与 `404` 以外的错误状态码（如 `401`、`403`、`429`、`5xx`）。

### 共享缓存与鉴权边界

- **查询参数归一化**：缓存键按查询参数名排序生成，参数顺序不同可共享同一缓存条目。
- **跨凭证共享（`CACHE_SHARE_PUBLIC=true`）**：对公开只读元数据接口，若请求携带 `api_key` 或 `Authorization`，生成缓存键时自动剥离凭证，使不同客户端以及每月轮换后的 TVDB JWT 共享同一份缓存。若请求未携带任何凭证，则跳过共享缓存并透传给上游返回 `401`。
- 若需要按客户端凭证严格隔离缓存，将 `CACHE_SHARE_PUBLIC` 设为 `false`。

### 磁盘缓存水位管理

L2 磁盘缓存采用两级哈希目录（`<CACHE_DIR>/<h[0:2]>/<h[2:4]>/<sha256>`），通过临时文件加 `rename` 原子写入，避免异常重启产生损坏文件。后台回收协程每 10 分钟或总大小超过 `CACHE_DISK_MAX_GB` 时执行清理：优先删除超出 Stale 窗口的过期文件，若仍超限则按最近访问时间（`mtime`）从旧到新淘汰至上限的 90%。

## 环境变量

所有变量均有默认值，未设置时直接按默认配置运行。

| 环境变量 | 默认值 | 类型 / 单位 | 说明 |
| :--- | :--- | :--- | :--- |
| `ADDR` | `:3000` | 地址 | HTTP 监听地址（未设置 `ADDR` 时也兼容读取 `PORT`） |
| `TZ` | `Asia/Shanghai` | 时区 | 容器运行与日志时间戳时区 |
| `CACHE_DIR` | `/data/cache` | 路径 | L2 磁盘缓存目录；设为空字符串可禁用磁盘缓存 |
| `CACHE_MEM_MAX_MB` | `256` | 整数（MiB） | L1 进程内 SIEVE 缓存字节上限；`0` 禁用 L1 |
| `CACHE_DISK_MAX_GB` | `10` | 整数（GiB） | L2 磁盘缓存总容量上限；`0` 禁用 L2 |
| `CACHE_MAX_ENTRY_MB` | `32` | 整数（MiB） | 单条响应允许缓存的最大体积（超出时图片自动回退流式透传） |
| `CACHE_SHARE_PUBLIC` | `true` | 布尔 | 公开只读元数据是否跨 `api_key`/JWT 共享缓存 |
| `REWRITE_TMDB_CONFIG_IMAGE_HOST` | `false` | 布尔 | 是否把 `/3/configuration` 中的 TMDB 图片基址改写为当前反代域名 |
| `API_TTL` | `1h` | Go duration | 常规 API 缓存新鲜期 |
| `API_STALE_TTL` | `24h` | Go duration | 常规 API 过期后的 Stale 宽限窗口（`0` 关闭 SWR） |
| `API_SHORT_TTL` | `30m` | Go duration | 搜索、榜单与更新类 API 缓存新鲜期 |
| `API_SHORT_STALE_TTL` | `2h` | Go duration | 搜索、榜单与更新类 API 的 Stale 宽限窗口 |
| `IMAGE_TTL` | `720h` | Go duration | 图片磁盘缓存新鲜期 |
| `IMAGE_STALE_TTL` | `720h` | Go duration | 图片磁盘缓存 Stale 宽限窗口 |
| `NEGATIVE_TTL` | `5m` | Go duration | `404` 负缓存时长（`0` 关闭负缓存） |
| `UPSTREAM_CONNECT_TIMEOUT` | `5s` | Go duration | 上游建连与 TLS 握手超时 |
| `UPSTREAM_HEADER_TIMEOUT` | `10s` | Go duration | 上游响应头超时 |
| `UPSTREAM_REQUEST_TIMEOUT` | `30s` | Go duration | 单次上游完整请求超时 |
| `UPSTREAM_MAX_RETRIES` | `1` | 整数 | 幂等请求（`GET`/`HEAD`）额外重试次数 |
| `UPSTREAM_RETRY_DELAY` | `100ms` | Go duration | 线性退避基准间隔（`429` 优先遵循 `Retry-After`，上限 10 秒） |
| `UPSTREAM_API_RPS` | `40` | 浮点数 | 单个 API 上游每秒令牌速率（`0` 关闭限流） |
| `UPSTREAM_API_BURST` | 同 `UPSTREAM_API_RPS` | 整数 | 单个 API 上游突发令牌容量 |
| `BREAKER_FAILURE_THRESHOLD` | `5` | 整数 | 单个上游连续失败触发熔断的次数阈值 |
| `BREAKER_RESET_TIMEOUT` | `30s` | Go duration | 熔断打开后进入半开探测的等待时长 |
| `SHUTDOWN_TIMEOUT` | `10s` | Go duration | 收到 `SIGINT`/`SIGTERM` 后的优雅关闭宽限期 |
| `LOG_LEVEL` | `info` | 枚举 | 日志级别：`debug`、`info`、`warn`、`error` |
| `TMDB_API_ORIGIN` | `https://api.themoviedb.org` | URL | 覆盖 TMDB API 上游地址 |
| `TMDB_IMAGE_ORIGIN` | `https://image.tmdb.org` | URL | 覆盖 TMDB 图片上游地址 |
| `TVDB_API_ORIGIN` | `https://api4.thetvdb.com` | URL | 覆盖 TVDB v4 API 上游地址 |
| `TVDB_ARTWORK_ORIGIN` | `https://artworks.thetvdb.com` | URL | 覆盖 TVDB 主图片上游地址 |
| `TVDB_LEGACY_ORIGIN` | `https://www.thetvdb.com` | URL | 覆盖 TVDB 旧版 `/banners/` 回退上游地址 |

## 监控、响应头与排障

### 响应头说明

- `X-Request-Id`：请求追踪 ID（客户端传入时沿用，未传入时自动生成），与日志字段 `request_id` 对应。
- `X-Cache`：缓存状态，可能取值包括 `HIT`（L1 内存命中）、`HIT-DISK`（L2 磁盘命中）、`STALE`（返回旧缓存并后台刷新，同时带 `Warning: 110`）、`REVALIDATED`（API 路由收到客户端 `Cache-Control: no-cache`/`max-age=0` 同步条件重验命中上游 `304` 并原地续期）、`REFRESH`（API 路由同步重验拿到上游新 `200` 并原地覆盖主缓存）、`NEGATIVE`（`404` 负缓存命中）、`MISS`（未命中回源）、`BYPASS`（不参与缓存）。
- `Age`：缓存条目的已存放秒数。

### Prometheus 指标（`/metrics`）

- `media_proxy_requests_total{provider,status_class}`：业务请求总数（`/healthz`、`/`、`/metrics` 不计入）。
- `media_proxy_cache_total{provider,result}`：按缓存结果（`mem_hit`、`disk_hit`、`stale`、`revalidate`、`miss`、`negative_hit`、`bypass`）统计的次数。
- `media_proxy_singleflight_shared_total{provider}`：被 `singleflight` 合并共享的并发 miss 次数。
- `media_proxy_upstream_requests_total{provider}` / `retries` / `errors` / `304` / `429` / `5xx`：各上游回源与异常统计。
- `media_proxy_circuit_state{provider}`：断路器当前状态（`0` 关闭、`1` 半开、`2` 熔断打开）。
- `media_proxy_cache_mem_entries` / `media_proxy_cache_mem_bytes` / `media_proxy_cache_disk_entries` / `media_proxy_cache_disk_bytes`：L1/L2 实时占用。

### 日志行为

- 容器标准输出为单行 JSON 日志；URL 中的 `api_key` 会自动脱敏为 `REDACTED`，客户端 `api_key` 携带零宽字符或空白字符时自动清洗并记录 `api_key_sanitized=true`。
- `/healthz` 正常探测仅输出在 `debug` 级别，避免刷屏；探测异常（`503`）自动以 `warn` 级别记录。

## 本地开发与验证

```bash
# 静态检查与竞态测试
go vet ./...
go test -race -count=1 ./...

# 交叉编译 Linux ARM64 静态二进制
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o media-proxy ./cmd/proxy
```
