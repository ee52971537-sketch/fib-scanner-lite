# Railway / generic PaaS image for fib-scanner-lite.
# Build: multi-stage, static binary into scratch (no shell, tiny).
# Runtime env (set in Railway Variables, never commit values):
#   DASHBOARD_USER / DASHBOARD_PASSWORD  - REQUIRED on a public domain
#   DATASOURCE=binance-swap|okx-swap     - default binance-swap
#   PORT                                 - injected by Railway
# Data dir /data holds config.json + snapshot + weekly cache;
# attach a Railway volume at /data to persist across redeploys.
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go fib.html ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /fib-scanner-lite .

FROM scratch
COPY --from=build /fib-scanner-lite /fib-scanner-lite
# CA certs for Binance/OKX HTTPS (scratch has none)
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
VOLUME ["/data"]
ENTRYPOINT ["/fib-scanner-lite", "-serve", "-addr", "0.0.0.0", "-dir", "/data"]
