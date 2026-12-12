# syntax=docker/dockerfile:1
# Multi-stage build for the Offline IT Operations Command Center.
# Stage 1: compile the single static Linux binary (stdlib only, no cgo).
FROM golang:1.24-alpine AS builder
WORKDIR /src

COPY go.mod ./
COPY . .

# The databank is embedded at build time via //go:embed databank.json.gz
# (compressed ~2.8 MB), so the build and runtime image never need the large
# raw databank.json present.
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -trimpath -o /out/IT_Troubleshooter .

# Stage 2: minimal, hardened runtime image.
FROM alpine:3.20

# Non-root user so the service never runs with elevated privileges.
RUN addgroup -S troubleshooter && adduser -S troubleshooter -G troubleshooter

WORKDIR /app
COPY --from=builder /out/IT_Troubleshooter /app/IT_Troubleshooter

RUN chown -R troubleshooter:troubleshooter /app
USER troubleshooter

# Runtime overrides may also be supplied via --env / compose:
#   PUBLIC_URL (https:// public hostname for QR/agent links),
#   TLS_CERT_FILE + TLS_KEY_FILE (serve HTTPS directly on PORT),
#   REQUIRE_CLIENT_TOKEN + CLIENT_TOKEN (optional API access gate).
# Leave those unset for plain HTTP behind a Caddy/cloudflared proxy.
ENV PORT=8080 \
    ORG_NAME="IT Operations Command Center" \
    ORG_TAGLINE="CompTIA Tech+ 6-Step Diagnostic Engine"

EXPOSE 8080

# Lightweight health probe against the read-only domains endpoint (served from
# the embedded databank fallback, so it is healthy even with no databank.json).
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD wget -q -O - http://127.0.0.1:8080/api/domains >/dev/null 2>&1 || exit 1

# Refuse to run with an unset or built-in-default admin PIN so the well-known
# credential is never accidentally exposed on a LAN port.
ENTRYPOINT ["sh", "-e", "-c", "if [ -z \"${ADMIN_PIN}\" ] || [ \"${ADMIN_PIN}\" = \"1234\" ]; then echo 'ADMIN_PIN must be set to a strong non-default value (see INSTALL.md Option D)' >&2; exit 1; fi; exec /app/IT_Troubleshooter"]