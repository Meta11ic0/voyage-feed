FROM golang:1.25.14-bookworm AS build
# 构建容器内的模块代理：默认国内镜像，换网络环境时用 --build-arg GOPROXY=... 覆盖。
ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd ./cmd
COPY dataset ./dataset
COPY engine ./engine
COPY store ./store
COPY httpapi ./httpapi
COPY internal ./internal
COPY stream ./stream
COPY data/dev.json ./data/dev.json
COPY data/scale.json ./data/scale.json
# 生效的代理与模块清单写进构建日志，模块来源可查。
RUN go env GOPROXY && go mod download && go list -m all
RUN CGO_ENABLED=0 go build -o /out/market-simulator ./cmd/market-simulator

FROM build AS test
COPY data/dev-src ./data/dev-src
COPY data/dev.report.json ./data/dev.report.json
# 停机预算用例要读 compose 里的停止宽限。
COPY compose.yaml compose.full.yaml compose.scale.yaml ./
RUN go vet ./... && go test -race ./...

FROM debian:bookworm-slim AS runtime
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates passwd \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 65532 --home-dir /app --shell /usr/sbin/nologin app \
    && mkdir -p /app \
    && chown 65532:65532 /app
COPY --from=build /out/market-simulator /app/market-simulator
COPY --from=build --chown=65532:65532 /src/data/dev.json /app/data/dev.json
COPY --from=build --chown=65532:65532 /src/data/scale.json /app/data/scale.json
USER 65532
ENTRYPOINT ["/app/market-simulator"]
