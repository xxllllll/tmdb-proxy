# tmdb-proxy

这是一个利用Vercel代理tmdb接口的仓库。

完全免费，但是每月有100GB流量限制，自用的话是完全够用的。

## 部署

[![Vercel](https://vercel.com/button)](https://vercel.com/import/project?template=https://github.com/imaliang/tmdb-proxy)

## 使用方法

1. 部署。部署有两种方法：
    + 一是直接点击上方按钮一键部署。
    + 二是先fork本项目，再登录 [Vercel](https://vercel.com/) 选择自己的仓库新建。

2. 绑定自己的域名(必须，因为自带的域名vercel.app在国内基本不可用)
    + 如果你没有域名，可以去 [腾讯云活动域名](https://curl.qcloud.com/ScJY3Hev) 注册一个，新用户1元1年。

3. 你自己绑定的域名就是tmdb的代理域名，会代理 api.themoviedb.org 和 image.tmdb.org

## Docker 部署

本项目也支持作为一个普通 Node 服务用 Docker 部署（同时代理 API 与图片）。

### 运行

```bash
docker build -t tmdb-proxy .
docker run --rm -p 3000:3000 tmdb-proxy
```

使用 GHCR 镜像（需要先把 `compose.yaml` 里的镜像地址改成你自己的）：

```bash
docker compose -f compose.yaml up -d
```

### 反向代理压缩建议

API 响应在本服务内会透明解压（gzip/br/deflate）再转发/缓存，因此 API 响应不会带 `Content-Encoding`；图片是原始字节流透传，保持上游原样。如果前面挂了 Nginx / Traefik / Caddy，建议只对 API 路径开启 gzip，图片路径（`/t/p/*`）保持不压缩——JPEG/WebP 已经是压缩格式，再压一遍只会白耗 CPU。

验收（把 `localhost:3000` 换成你的入口地址，需要你自己的 TMDB 凭证）：

```bash
# API：第二次请求应命中缓存（X-Cache: HIT，且带 Cache-Control/Age 头）
curl -sS -D- -o /dev/null 'http://localhost:3000/3/configuration?api_key=<YOUR_TMDB_API_KEY>'
curl -sS -D- -o /dev/null 'http://localhost:3000/3/configuration?api_key=<YOUR_TMDB_API_KEY>'

# 健康检查：真实探测 API 上游连通性
curl -sS 'http://localhost:3000/healthz'
# 指标：Prometheus 文本格式
curl -sS 'http://localhost:3000/metrics'
```

### 发布与回归

+ 缓存是进程内 `TtlCache`，多副本之间不共享；多副本部署会降低命中率（如需跨副本共享需引入外部缓存）。
+ 缓存有双重预算：条目数（`MAX_CACHE_SIZE`）+ 总字节数（`CACHE_MAX_BYTES`），超预算时按最早过期优先淘汰；单条超 `MAX_CACHE_BODY_BYTES` 不缓存。
+ 过期条目会保留一个 `CACHE_STALE_TTL_MS` 窗口用于 stale-while-revalidate：过期后先回旧数据（响应带 `Warning: 110`），同时后台单飞刷新，刷新失败继续用旧值。
+ 404 响应会以 `NEGATIVE_CACHE_TTL_MS`（默认 5 分钟）负缓存：客户端反复请求不存在的资源（如 `episode/0`）不再每次回源；命中时原样返回 404 和 TMDB 错误体。其余非 200 状态（401/403/5xx 等）不缓存。
+ 上游故障保护：建连/无活动超时、幂等请求重试（网络错误 + 429 Retry-After 退避 + 5xx）、断路器（连续失败阈值后快速失败并半开探测）。

### 示例

API（需要你自己的 TMDB 凭证，二选一）：

```bash
curl -H 'Authorization: Bearer <YOUR_TMDB_TOKEN>' 'http://localhost:3000/3/configuration'
# 或：curl 'http://localhost:3000/3/configuration?api_key=<YOUR_TMDB_API_KEY>'
```

图片：

```bash
curl -I 'http://localhost:3000/t/p/original/xxxx.jpg'
```

### 环境变量

+ `PORT`：监听端口（默认 3000）
+ `TZ`：日志时间戳时区（如 `Asia/Shanghai`；不设置则用容器默认时区）
+ `TMDB_API_BASE_URL`：TMDB API 上游（默认 `https://api.themoviedb.org`）
+ `TMDB_IMAGE_BASE_URL`：TMDB 图片上游（默认 `https://image.tmdb.org`）
+ `UPSTREAM_FORWARD_ALL_HEADERS`：是否透传所有请求头（默认 `false`，只透传白名单）
+ `UPSTREAM_KEEP_ALIVE`：是否启用上游 keep-alive（默认 `false`）
+ `UPSTREAM_CONNECT_TIMEOUT_MS`：上游建连超时（默认 5000）
+ `UPSTREAM_INACTIVITY_TIMEOUT_MS`：上游响应体无活动超时（默认 10000）
+ `UPSTREAM_MAX_RETRIES`：幂等请求（GET/HEAD）额外重试次数（默认 1，即最多 2 次尝试）
+ `UPSTREAM_RETRY_DELAY_MS`：重试间隔（默认 50）
+ `UPSTREAM_CIRCUIT_BREAKER_THRESHOLD`：断路器连续失败阈值（默认 5）
+ `UPSTREAM_CIRCUIT_BREAKER_RESET_MS`：断路器打开后的复位窗口（默认 30000，之后半开探测）
+ `UPSTREAM_MAX_BODY_BYTES`：API 响应体上限，超限返回 502（默认 16777216，防内存打爆）
+ `CACHE_DURATION_MS`：API GET 缓存 TTL（默认 600000）
+ `CACHE_STALE_TTL_MS`：过期条目保留为 stale 的窗口（默认等于 `CACHE_DURATION_MS`，0 关闭 SWRE）
+ `NEGATIVE_CACHE_TTL_MS`：404 负缓存 TTL（默认 300000；0 关闭，即 404 每次都回源）
+ `CACHE_MAX_BYTES`：缓存总字节预算（默认 134217728，超预算按最早过期优先淘汰）
+ `CACHE_MISS_SINGLEFLIGHT`：是否合并同一 cacheKey 的并发 cache miss（默认 `true`）
+ `MAX_CACHE_SIZE`：最大缓存条目数（默认 1000）
+ `MAX_CACHE_BODY_BYTES`：单条缓存最大响应体（默认 1048576）
+ `ACCESS_LOG_SAMPLE_RATE`：访问日志采样率（`0..1`，默认 `1`；仅对 <400 的 `request.end` 生效，4xx/5xx/aborted 仍全量记录）
+ `SHUTDOWN_TIMEOUT_MS`：优雅关闭宽限期（默认 10000，超时强制退出）

### 日志与排障

+ 容器日志会输出 JSON 行日志（`request.end`/`request.aborted`/`config`/`cache.*`/`proxy.error`），包含 `request_id`、`path`（会对 `api_key` 脱敏）、上游状态/耗时、缓存命中信息等；时间戳为本地时区（`TZ`）。
+ 每个响应会带 `X-Request-Id`，方便把客户端请求和后端日志关联起来。
+ 缓存命中响应带 `X-Cache: HIT/STALE/MISS`、`Cache-Control`、`Age` 头，stale 响应额外带 `Warning: 110`。
+ 如果请求里的 `api_key` 带有零宽字符/空白字符，会自动清理，并在日志里标记 `api_key_sanitized=true`。
+ 上游故障会按策略重试（网络错误/429/5xx，仅 GET/HEAD），并用 `upstream_attempts`/`upstream_retry_reason`/`upstream_retry_delay_ms` 记录；连续失败会打开断路器（`circuit_rejected_total` 计数，`/metrics` 可查状态）。
+ 运维端点：`/`（存活）、`/healthz`（真实探测 API 上游）、`/metrics`（Prometheus 文本：请求/缓存命中率/上游错误/内存/缓存占用/断路器状态）。

## GitHub Actions 自动构建镜像

仓库内已添加工作流（`.github/workflows/docker.yml`），推送到 `main/master` 或打 tag（`v*`）时会构建并推送到 GHCR：

```bash
docker pull ghcr.io/<owner>/<repo>:latest
```

## 感谢

[本项目 CDN 加速及安全防护由 Tencent EdgeOne 赞助](https://edgeone.ai/zh?from=github)

<!-- markdownlint-disable MD033 -->
<a href="https://edgeone.ai/zh?from=github">
  <img src="https://edgeone.ai/media/34fe3a45-492d-4ea4-ae5d-ea1087ca7b4b.png" width="400" alt="Tencent EdgeOne">
</a>
<!-- markdownlint-enable MD033 -->
