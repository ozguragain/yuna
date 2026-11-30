# orchestrator — Slack/Socket Mode + DB yürütücü (Go).
# İki aşama: golang ile derle, alpine ile çalıştır (imaj ~20MB).
FROM golang:1.26-alpine AS build

WORKDIR /src

# Copy both files before downloading so module verification is reproducible.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# modernc.org/sqlite saf Go olduğu için CGO gerekmez.
RUN CGO_ENABLED=0 GOOS=linux go build \
     -trimpath -buildvcs=false -ldflags="-s -w" \
     -o orchestrator ./cmd/server \
 && CGO_ENABLED=0 GOOS=linux go build \
     -trimpath -buildvcs=false -ldflags="-s -w" \
     -o schemadump ./cmd/schemadump \
 && CGO_ENABLED=0 GOOS=linux go build \
     -trimpath -buildvcs=false -ldflags="-s -w" \
     -o ask ./cmd/ask \
 && CGO_ENABLED=0 GOOS=linux go build \
     -trimpath -buildvcs=false -ldflags="-s -w" \
     -o slackprobe ./cmd/slackprobe

FROM alpine:3.20

# ca-certificates: Slack WSS/TLS. tzdata: TZ=Europe/Istanbul.
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -u 10001 app \
 && mkdir -p /var/lib/orchestrator \
 && chown 10001:10001 /var/lib/orchestrator

WORKDIR /app
COPY --from=build /src/orchestrator /app/orchestrator
# Operator tool: writes /data/schema_dump.json on an explicit `make dump-schema`.
COPY --from=build /src/schemadump /app/schemadump
# Measurement tool: one question, one statement, one table. Not the product path.
COPY --from=build /src/ask /app/ask
# Transport probe: auth.test plus one socket, so the socket path is observable
# before any handler exists.
COPY --from=build /src/slackprobe /app/slackprobe

USER app

# Compose healthcheck'i busybox wget ile 127.0.0.1:8081/healthz'i yoklar.
# (distroless tabana geçersen wget/sh olmaz; healthcheck'i binary'ye taşı.)
EXPOSE 8081

ENTRYPOINT ["/app/orchestrator"]
