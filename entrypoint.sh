#!/bin/sh
# Optional Cloudflare Tunnel sidecar: when TUNNEL_TOKEN is set (Railway
# Variables, never commit the value), run the fib.hegel.xyz.ci tunnel
# connector in this container so the original hostname + Cloudflare
# Access keep working with the scanner on Railway. The tunnel's public
# hostname origin is http://localhost:25892 (scanner also listens
# there when TUNNEL_TOKEN is set).
if [ -n "$TUNNEL_TOKEN" ]; then
  umask 077
  printf '%s' "$TUNNEL_TOKEN" > /tmp/cf-tunnel-token
  /usr/local/bin/cloudflared --no-autoupdate tunnel run \
    --token-file /tmp/cf-tunnel-token &
fi
exec /fib-scanner-lite -serve -addr 0.0.0.0 -dir /data
