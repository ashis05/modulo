# Modulo agent image. Build from the repo root (the go.work workspace needs contracts/):
#   docker build -f agent/Dockerfile --build-arg VERSION=$(git rev-parse HEAD) .
FROM golang:1.27.4-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.work ./
COPY contracts/go.mod contracts/
COPY agent/go.mod agent/go.sum agent/
RUN cd agent && go mod download
COPY contracts contracts
COPY agent agent
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/modulo-agent ./agent/cmd/modulo-agent

# Railpack, pinned and checked against the release's checksums.txt.
FROM alpine:3.23 AS railpack
ARG RAILPACK_VERSION=v0.45.0
ARG RAILPACK_SHA256_AMD64=532518acd96b20b2589c91f64e55864a2db1920731b92baa78db3f23e5055fa2
ARG RAILPACK_SHA256_ARM64=83648f113ad80d698c2074adbd3bc1766e5482f1a0ce95bb9b0ea5a54d56aa4d
RUN set -eu; \
    case "$(uname -m)" in \
      x86_64) arch=x86_64; sum="$RAILPACK_SHA256_AMD64" ;; \
      aarch64) arch=arm64; sum="$RAILPACK_SHA256_ARM64" ;; \
      *) echo "unsupported arch" >&2; exit 1 ;; \
    esac; \
    f="railpack-${RAILPACK_VERSION}-${arch}-unknown-linux-musl.tar.gz"; \
    wget -q -O "/tmp/$f" "https://github.com/railwayapp/railpack/releases/download/${RAILPACK_VERSION}/$f"; \
    echo "$sum  /tmp/$f" | sha256sum -c -; \
    mkdir /out; tar -xzf "/tmp/$f" -C /out; \
    test -x /out/railpack

FROM alpine:3.23
RUN apk add --no-cache ca-certificates \
    && mkdir /work && chown 10002:10002 /work
COPY --from=build /out/modulo-agent /usr/local/bin/modulo-agent
COPY --from=railpack /out/railpack /usr/local/bin/railpack
USER 10002:10002
WORKDIR /work
ENTRYPOINT ["/usr/local/bin/modulo-agent"]
