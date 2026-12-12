.PHONY: build dist install

build:
	go build -trimpath -ldflags "-s -w" -o nook .

install:
	@test "$$(id -u)" -eq 0 || { echo "Run 'sudo make install' as root."; exit 1; }
	@systemctl show-environment >/dev/null 2>&1 || { echo "A running systemd system is required to install the startup service."; exit 1; }
	sh ./install-deps.sh
	install -d -m 0755 /opt/nook /var/lib/nook
	go build -trimpath -ldflags "-s -w" -o /opt/nook/nook .
	install -m 0644 nook.service /etc/systemd/system/nook.service
	systemctl daemon-reload
	systemctl enable --now nook.service

# cross-compile for common home servers
dist:
	GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/nook-linux-amd64 .
	GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o dist/nook-linux-arm64 .
