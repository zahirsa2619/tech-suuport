#!/usr/bin/env bash
set -e

APP_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Detect root vs sudo environment automatically
if [ "$(id -u)" -eq 0 ]; then
  SUDO=""
elif command -v sudo >/dev/null 2>&1; then
  SUDO="sudo"
else
  echo "Error: Run this script as root (su -) or install sudo first."
  exit 1
fi

# Match service user to the directory owner (or fallback to current/sudo user)
APP_USER="${SUDO_USER:-$(stat -c '%U' "$APP_DIR" 2>/dev/null || echo "$USER")}"

echo "=== 1. Checking Go Toolchain ==="
if ! command -v go >/dev/null 2>&1; then
  $SUDO apt-get update && $SUDO apt-get install -y golang-go
fi

echo "=== 2. Building Linux Server & Portable Windows Binaries ==="
cd "$APP_DIR"
go mod init troubleshooter 2>/dev/null || true
gofmt -w main.go
go vet ./...
go build -ldflags="-s -w" -o IT_Troubleshooter .
GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o IT_Troubleshooter_Portable.exe .
$SUDO chown -R "$APP_USER:$APP_USER" "$APP_DIR"

echo "=== 3. Configuring 24/7 systemd Service on Port 8080 ==="
$SUDO tee /etc/systemd/system/it-troubleshooter.service >/dev/null << UNIT
[Unit]
Description=Offline IT Operations Command Center
After=network.target

[Service]
Type=simple
User=$APP_USER
WorkingDirectory=$APP_DIR
ExecStart=$APP_DIR/IT_Troubleshooter
Restart=always
RestartSec=3
Environment="ADMIN_PIN=1234"
Environment="ORG_NAME=ZAHIR IT Support Centre"
Environment="ORG_TAGLINE=CompTIA Tech+ 6-Step Diagnostic Engine"

[Install]
WantedBy=multi-user.target
UNIT

$SUDO systemctl daemon-reload
$SUDO systemctl enable --now it-troubleshooter.service
echo "=== Done! Running at http://$(hostname -I | awk '{print $1}'):8080 (Service user: $APP_USER) ==="
