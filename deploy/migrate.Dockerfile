# Modulo migrate image: goose plus db/migrations. Build from the repo root:
#   docker build -f deploy/migrate.Dockerfile .
FROM golang:1.27.1-alpine AS goose
WORKDIR /src
COPY tools/go.mod tools/go.sum ./
RUN GOWORK=off CGO_ENABLED=0 GOBIN=/out go install github.com/pressly/goose/v3/cmd/goose

FROM alpine:3.23
COPY --from=goose /out/goose /usr/local/bin/goose
COPY db/migrations /migrations
COPY deploy/migrate-entrypoint.sh /usr/local/bin/migrate-entrypoint.sh
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/migrate-entrypoint.sh"]
