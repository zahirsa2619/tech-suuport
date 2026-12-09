#!/usr/bin/env bash
set -e

APP_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP_USER="${SUDO_USER:-$USER}"

echo "=== Installing Go (if not present) ==="
if ! command -v go >/dev/null 2>&1; then
  sudo apt-get update && sudo apt-get install -y golang-go
fi

echo "=== Building Linux Server & Portable Windows Binaries ==="
cd "$APP_DIR"
go mod init troubleshooter 2>/dev/null || true
gofmt -w main.go
go vet ./...
go build -ldflags="-s -w" -o IT_Troubleshooter .
GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o IT_Troubleshooter_Portable.exe .
sudo chown -R "$APP_USER:$APP_USER" "$APP_DIR"

echo "=== Configuring 24/7 systemd Service on Port 8080 ==="
sudo tee /etc/systemd/system/it-troubleshooter.service >/dev/null << UNIT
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

sudo systemctl daemon-reload
sudo systemctl enable --now it-troubleshooter.service
echo "=== Done! Running at http://$(hostname -I | awk '{print $1}'):8080 ==="
