FROM golang:1.23
WORKDIR /src
COPY . .
RUN go build -o /app/app ./cmd/server
USER root
ENTRYPOINT ["/app/app"]
