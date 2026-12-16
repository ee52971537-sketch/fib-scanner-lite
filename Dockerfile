# Railway / generic PaaS image for fib-scanner-lite.
# Build: multi-stage, static binary + cloudflared sidecar on alpine.
# Runtime env (set in Railway Variables, never commit values):
#   DASHBOARD_USER / DASHBOARD_PASSWORD  - REQUIRED on a public domain
#   DATASOURCE=binance-swap|okx-swap     - default binance-swap
#   PORT                                 - injected by Railway
#   TUNNEL_TOKEN                         - optional; runs the
#     fib.hegel.xyz.ci Cloudflare Tunnel connector in-container
#     (origin http://localhost:25892, Access unchanged)
# Data dir /data holds config.json + snapshot + weekly cache;
# attach a Railway volume at /data to persist across redeploys.
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go fib.html ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /fib-scanner-lite .
RUN wget -qO /cloudflared \
      https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64 \
 && chmod +x /cloudflared

FROM alpine:3.20
RUN apk add --no-cache ca-certificates
COPY --from=build /fib-scanner-lite /fib-scanner-lite
COPY --from=build /cloudflared /usr/local/bin/cloudflared
COPY entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh
ENTRYPOINT ["/entrypoint.sh"]
