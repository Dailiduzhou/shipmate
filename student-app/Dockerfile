# 不使用 `# syntax=` 外部 frontend：buildexecd 以 `rootlesskit --net=none`
# 启动 buildkitd，任何远端 frontend 镜像都无法解析；内置 dockerfile.v0
# 已支持本文件使用的多阶段与 `--mount=type=cache`。
# student-app 多阶段构建：
#   build 阶段：固定 @sha256 digest 的 golang 工具链 + BuildKit 依赖缓存挂载 + 可选国内 GOPROXY ARG；
#   运行阶段：FROM scratch（零系统层：无 shell/包管理器/编译器/构建缓存/.git，扫描面归零），
#             非根 UID 10001:10001 运行，内建 healthcheck 自检。
#
# 基础镜像 digest 固定（跨架构 manifest-list digest）：
#   golang:1.27.4-alpine = sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280
# 运行阶段无任何基础层（scratch 为空内容引用，不存在可被替换的镜像层序列）。
ARG GOLANG_IMAGE=golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280

FROM ${GOLANG_IMAGE} AS build

# 可选国内源：CI/本地经 --build-arg GOPROXY_URL=https://goproxy.cn,direct 覆盖。
ARG GOPROXY_URL=https://proxy.golang.org,direct
# 构建身份由 CI 注入（-ldflags -X），本地缺省为 dev。
ARG APP_ID=student-app
ARG SOURCE_SHA=dev
ARG BUILD_ID=dev
# BuildKit 平台注入（无 buildx 环境回退 amd64）。
ARG TARGETOS=linux
ARG TARGETARCH=amd64

ENV CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH}
WORKDIR /src

# 先复制模块清单以利用缓存挂载。
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=bind,target=/workspace,ro \
    GOPROXY=${GOPROXY_URL} go mod download

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=bind,target=/workspace,ro \
    go -C /workspace build -trimpath \
      -ldflags "-s -w \
        -X github.com/shipmate-demo/student-app/internal/version.appID=${APP_ID} \
        -X github.com/shipmate-demo/student-app/internal/version.sourceSHA=${SOURCE_SHA} \
        -X github.com/shipmate-demo/student-app/internal/version.buildID=${BUILD_ID}" \
      -o /out/app ./cmd/app

FROM scratch

# OCI 元数据（SBOM/镜像审计用）。
LABEL org.opencontainers.image.title="student-app" \
      org.opencontainers.image.description="同舟标杆业务应用：Go HTTP + PostgreSQL，三子命令单静态二进制" \
      org.opencontainers.image.licenses="Apache-2.0"

COPY --from=build /out/app /app/app
COPY migrations/*.up.sql /app/migrations/

USER 10001:10001

# serve 监听 0.0.0.0:8080；宿主模板将槽位端口绑定到 127.0.0.1:18080/:18081。
EXPOSE 8080

# 容器自检使用内建 healthcheck 子命令（无需 curl/wget）。
HEALTHCHECK --interval=5s --timeout=2s --start-period=15s --retries=6 \
  CMD ["/app/app", "healthcheck"]

CMD ["/app/app", "serve"]
