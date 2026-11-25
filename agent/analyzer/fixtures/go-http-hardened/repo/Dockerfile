# syntax=docker/dockerfile:1
FROM golang:1.23.4-alpine3.21@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 go build -o /out/app ./cmd/app

FROM gcr.io/distroless/static-debian12:nonroot@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
WORKDIR /
COPY --from=build /out/app /app
COPY migrations /app/migrations
USER 10001:10001
HEALTHCHECK --interval=15s --timeout=3s CMD ["/app", "healthcheck"]
ENTRYPOINT ["/app"]
