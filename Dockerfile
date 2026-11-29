# 构建阶段：Go 版本固定到 go.mod 要求的最低版本（go 1.23.0），与 .github/workflows/ci.yml 的
# setup-go（stable，始终 >= 1.23）保持同一条版本策略；升级 go.mod 时两处一起改。
# 如需完全可复现，可把基础镜像固定到 digest（当前沿用 bookworm 标签以跟随安全更新）。
FROM golang:1.23-bookworm AS build
WORKDIR /src
# golang 官方镜像不含 python3，而 bundled_frp.prepare 需要它下载/校验官方 frp 二进制（#49）。
RUN apt-get update && apt-get install -y --no-install-recommends python3 && rm -rf /var/lib/apt/lists/*
COPY go.mod VERSION README.md ./
COPY cmd ./cmd
COPY internal ./internal
COPY web ./web
# frp_version.txt 固定上游 frp 版本；bundled_frp.py 用 /releases/tags/<tag> 取元数据并强制校验 digest。
COPY scripts/bundled_frp.py scripts/frp_version.txt ./scripts/
ARG TARGETARCH=amd64
# GITHUB_TOKEN 只用于打包阶段查询上游 release（匿名调用会被 GitHub 限流）；未提供时退化为匿名请求。
ARG GITHUB_TOKEN=""
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/kurumifrp ./cmd/kurumi && \
    GITHUB_TOKEN="${GITHUB_TOKEN}" python3 -c "import sys; sys.path.insert(0, 'scripts'); import bundled_frp; bundled_frp.prepare('linux_${TARGETARCH}', '/out/bundled')"

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
# 以固定的非 root UID 运行，避免宿主绑定挂载的 ./data 变成 root 所有（#56）。
RUN useradd --system --uid 10001 --user-group --home-dir /opt/kurumifrp --shell /usr/sbin/nologin kurumifrp
WORKDIR /opt/kurumifrp
COPY --from=build --chown=kurumifrp:kurumifrp /out/kurumifrp /opt/kurumifrp/kurumifrp
COPY --from=build --chown=kurumifrp:kurumifrp /out/bundled /opt/kurumifrp/bundled
# data 由 VOLUME 声明；预先建好并整体交给 kurumifrp（含 bundled/ 以便二进制热替换），
# 否则非 root 首次启动无写权限。
RUN mkdir -p /opt/kurumifrp/data && chown -R kurumifrp:kurumifrp /opt/kurumifrp && chmod 0700 /opt/kurumifrp/data
VOLUME ["/opt/kurumifrp/data"]
USER kurumifrp
EXPOSE 9000 7000
ENTRYPOINT ["/opt/kurumifrp/kurumifrp", "-default-host", "0.0.0.0", "-data", "/opt/kurumifrp/data"]
