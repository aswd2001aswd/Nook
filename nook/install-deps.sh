#!/bin/sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "Run this script as root (for example, with 'sudo make install')." >&2
	exit 1
fi

if [ ! -r /etc/os-release ]; then
	echo "Cannot identify this Linux distribution." >&2
	exit 1
fi

. /etc/os-release
case "${ID:-}" in
debian|ubuntu) ;;
*)
	echo "Automatic dependency installation supports Debian and Ubuntu only." >&2
	exit 1
	;;
esac

docker_ready=0
if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
	docker_ready=1
elif command -v docker >/dev/null 2>&1; then
	echo "Docker is already installed but Docker Compose v2 is unavailable. Resolve the existing Docker installation before installing Nook." >&2
	exit 1
else
	for package in docker.io docker-ce docker-ce-cli docker-compose docker-compose-v2 docker-compose-plugin podman-docker containerd containerd.io runc; do
		if dpkg-query -W -f='${db:Status-Status}' "$package" 2>/dev/null | grep -qx installed; then
			echo "Conflicting Docker/container package '$package' is already installed. Nook will not remove or replace it automatically." >&2
			exit 1
		fi
	done
fi

export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get upgrade -y
apt-get install -y ca-certificates curl golang-go make systemd util-linux samba samba-common-bin nfs-common cifs-utils

go_version=$(go version)
go_major=$(printf '%s\n' "$go_version" | sed -n 's/^go version go\([0-9][0-9]*\)\.\([0-9][0-9]*\).*/\1/p')
go_minor=$(printf '%s\n' "$go_version" | sed -n 's/^go version go\([0-9][0-9]*\)\.\([0-9][0-9]*\).*/\2/p')
if [ -z "$go_major" ] || [ -z "$go_minor" ] || [ "$go_major" -lt 1 ] || { [ "$go_major" -eq 1 ] && [ "$go_minor" -lt 22 ]; }; then
	echo "Nook requires Go 1.22 or later; installed version is: $go_version" >&2
	exit 1
fi

if [ "$docker_ready" -eq 0 ]; then
	suite="${UBUNTU_CODENAME:-${VERSION_CODENAME:-}}"
	if [ -z "$suite" ]; then
		echo "Could not determine the Debian/Ubuntu release codename for Docker's package repository." >&2
		exit 1
	fi
	case "$suite" in
	*[!A-Za-z0-9._-]*)
		echo "The Debian/Ubuntu release codename contains unsupported characters." >&2
		exit 1
		;;
	esac

	if ! grep -RqsF "https://download.docker.com/linux/$ID" /etc/apt/sources.list /etc/apt/sources.list.d 2>/dev/null; then
		install -m 0755 -d /etc/apt/keyrings
		key_tmp=$(mktemp /etc/apt/keyrings/docker.asc.XXXXXX)
		trap 'rm -f "$key_tmp"' EXIT HUP INT TERM
		curl -fsSL "https://download.docker.com/linux/$ID/gpg" -o "$key_tmp"
		install -m 0644 "$key_tmp" /etc/apt/keyrings/docker.asc
		rm -f "$key_tmp"
		trap - EXIT HUP INT TERM
		printf 'Types: deb\nURIs: https://download.docker.com/linux/%s\nSuites: %s\nComponents: stable\nArchitectures: %s\nSigned-By: /etc/apt/keyrings/docker.asc\n' \
			"$ID" "$suite" "$(dpkg --print-architecture)" > /etc/apt/sources.list.d/docker.sources
	fi

	apt-get update
	apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
fi

systemctl enable --now docker.service
