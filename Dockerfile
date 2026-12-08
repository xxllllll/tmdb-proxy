FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

WORKDIR /src

RUN apk add --no-cache ca-certificates && mkdir -p /empty

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

ARG TARGETOS
ARG TARGETARCH

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags="-s -w" -o /out/media-proxy ./cmd/proxy

FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /empty /data/cache
COPY --from=builder /empty /tmp
COPY --from=builder /out/media-proxy /media-proxy

ENV ADDR=:3000 \
    TZ=Asia/Shanghai \
    CACHE_DIR=/data/cache

VOLUME ["/data/cache"]
EXPOSE 3000

ENTRYPOINT ["/media-proxy"]
