FROM golang:1.21-alpine
WORKDIR /work
COPY . .
ENV APP_ENV=production
RUN go build -o /server .
USER root
ENTRYPOINT ["/server"]
