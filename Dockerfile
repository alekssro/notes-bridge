FROM golang:1.27-alpine AS builder

WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal

ARG VERSION=dev
RUN CGO_ENABLED=0 go build -ldflags="-s -w -X main.version=${VERSION}" -o /out/notes-bridge ./cmd/notes-bridge

FROM python:3.12-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    libcairo2 \
    openssh-client \
    && rm -rf /var/lib/apt/lists/* \
    && pip install --no-cache-dir rmc cairosvg

RUN groupadd --gid 1001 notesbridge \
    && useradd --uid 1001 --gid 1001 --create-home notesbridge \
    && mkdir -p /vault /data \
    && chown -R 1001:1001 /vault /data

COPY --from=builder /out/notes-bridge /usr/local/bin/notes-bridge

USER 1001
ENV LISTEN_ADDR=:8080 \
    VAULT_DIR=/vault \
    STATE_DIR=/data

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/notes-bridge"]
