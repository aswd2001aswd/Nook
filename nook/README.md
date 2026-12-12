# Nook

A small personal-cloud dashboard, written from scratch in Go (standard library only, no dependencies).

## What works today

- First-run account setup, signed-cookie sessions, CSRF header check, login rate limiting
- Live system stats: CPU, memory, storage, network, load, uptime, temperature
- In-place Nook self-update from the Home page
- Docker containers: list, start, stop, restart, logs, remove (via the Docker Engine socket)
- App store: JSON app definitions, customizable installs with CPU/RAM limits, live progress and image-pull output, and safe container redeployment with persistent app data; home-page app controls allow editing and restarting
- LinuxServer.io catalog: 249 app definitions converted from the LinuxServer App Store archive, with Docker images, TCP ports, persistent volumes, and environment defaults
- BigBear CasaOS catalog: 22 compatible single-container app definitions adapted from a 2023 snapshot of the [BigBear CasaOS App Store mirror](https://github.com/toricorn/big-bear-casaos). The requested upstream archive was unavailable at import time. Duplicate apps, multi-container stacks, fixed-credential entries, unsupported host mounts, and settings Nook cannot represent are omitted; see [the retained MIT license](apps/BIGBEAR-LICENSE).
- Compose import: validate and deploy uploaded or pasted YAML with Docker Compose
- Storage: mount existing filesystem partitions persistently under `/mnt/nook`
- Network storage: mount NFS and SMB/CIFS shares persistently in the Files app
- File manager confined to one folder: browse, search, drag-and-drop upload, download, preview common media and text, edit text files, create text files, rename, delete, and create folders
- Samba shares: create a share by right-clicking a folder in Files or using its share button; manage shares in Files, authenticated with the signed-in Nook account

## Run it

    make build
    ./nook -addr :8080 -data ./data -files ./data/files

Open http://localhost:8080 and create your account.

Flags: `-addr`, `-data`, `-files`, `-docker` (socket path), `-apps` (extra app definitions folder).

## Start Nook at boot

On a Linux host running systemd, install and enable the included service from this directory:

    sudo make install

On Debian and Ubuntu, this updates and upgrades system packages, installs Nook's required packages, and installs Docker Engine with the Compose plugin if a compatible Docker installation is not already present. It then builds Nook into `/opt/nook`, installs the systemd unit, and enables and starts `nook.service` for future boots. System upgrades can update unrelated software and may require a reboot. If an incompatible Docker package is already installed, the installer stops without removing or replacing it. Check service status with `systemctl status nook` and view logs with `journalctl -u nook`.

## Host requirements

Nook must run as root to manage persistent mounts and the host Samba configuration. The automatic installer supports Debian and Ubuntu with apt; on other distributions, install Go 1.22+, Docker Engine with the Compose plugin, `lsblk`, systemd, Samba (`smbd`, `smbpasswd`, `testparm`), the NFS client, and CIFS mount tools manually. The Samba service is installed but not enabled automatically.

On startup, Nook creates `Documents`, `Data`, and `Media` inside its configured Files root. The included `nook.service` sets that root to `/home`, so those folders appear directly in the Files page. This also lets authenticated Nook users read and write all content under `/home`, including other users' home directories. Set `-files` to a dedicated directory or `/home/<user>` instead if that access is not intended.

New app-store installs put bind-mounted app data under `Data/<app-name>` in the Files root. Existing app data under `Data/<app-id>` is moved to the app-name folder when that app is next redeployed, and restored if the replacement fails. Renaming an installed app also migrates its app-name data folder and updates volume paths under `/DATA/AppData/<old-name>`. App Store edits persist the title, icon and Web UI URLs, image, network, TCP/UDP ports, volumes, environment, devices, command, privileges, RAM limit, CPU shares, restart policy, capabilities, and hostname. `/DATA/<path>` volume sources resolve beneath the configured Files root; `/DATA/AppData/<path>` resolves beneath its `Data` directory. CPU Shares set Docker's relative CPU weight (Low 512, Medium 1024, High 2048); they do not impose a CPU quota. Redeploying stops and replaces the container while preserving files. Installed apps can also be edited or restarted from their Home page tiles; app settings can be edited from the Containers page. Existing unmanaged containers keep their current bind mounts and data; removing and reinstalling a container uses the new location but does not migrate old data. Docker images remain in Docker's own storage.

The Storage page can mount existing filesystems under `/mnt/nook` and format unmounted partitions as ext4 after an explicit typed confirmation. Formatting permanently erases the selected partition. Nook blocks formatting the root/system disk and any mounted or Nook-managed partition; it never formats disks automatically. Mounts are enabled with systemd mount units; unmounting disables the unit.

The Files app can mount NFS exports and SMB/CIFS shares under its `Network` folder. These mounts persist through systemd and reconnect after boot when networking is available. SMB credentials are stored in a root-only file under Nook's data directory and are removed when the mount is removed; guest access and read-only mounts are also supported. Nook does not store passwords in its network-mount state file.

New Samba shares use the signed-in Nook username. Create and remove shares in the Files app; right-click a folder or select its share button to create one. On account setup and each successful sign-in, Nook passes the Nook password to `smbpasswd` over standard input so Samba authentication uses the same password; Nook does not store it in plaintext. A matching local Linux account is required. If Samba is not installed/configured or the username has no matching Linux account, sign-in still succeeds and Nook shows a warning. The share path must be under the configured files folder or `/mnt/nook`, and the account needs filesystem permissions for that folder. Existing shares keep their current configured users; read-only is enabled by default for new shares. New files can be created as supported text formats from the Files toolbar; creating a file never overwrites an existing entry.

Compose imports can be uploaded or pasted, are limited to 1 MiB, and are stored under `<data>/compose/<project>/compose.yaml`. Nook validates the YAML, then runs `docker compose up -d` without a shell. Review Compose files before deploying: they can publish ports, mount host paths, and request privileged access. Relative paths resolve inside the stored project directory; upload or provision any referenced files there separately.

## Add your own apps

Drop a JSON file into a folder and start Nook with `-apps /path/to/folder`:

    {
      "schema": 1,
      "id": "myapp",
      "name": "My App",
      "description": "What it does, in one sentence.",
      "icon": "🧩",
      "icon_url": "https://example.com/icon.png",
      "web_ui": "http://{host}:8090/",
      "image": "vendor/image:tag",
      "network": "bridge",
      "memory_limit_mb": 1024,
      "cpu_shares": 1024,
      "restart_policy": "unless-stopped",
      "ports": [{ "host": 8090, "container": 80, "protocol": "tcp" }],
      "volumes": [{ "host": "{data}/config", "container": "/config" }],
      "env": { "KEY": "value" },
      "devices": [{ "host": "/dev/dri", "container": "/dev/dri", "permissions": "rwm" }],
      "command": ["--example-flag"],
      "privileged": false,
      "cap_add": ["NET_ADMIN"],
      "hostname": "my-app"
    }

`{data}` expands to `Data/<app-name>` under Nook's configured Files root. CasaOS-style `/DATA/...` host paths are also supported and remain confined to that Files root. `{host}` in a Web UI URL expands to the browser's current hostname.
`memory_limit_mb` is an optional RAM limit in MiB; omit it or set it to `0` for no limit.

## Security notes

Nook can control Docker and read/write files, which is root-equivalent. Keep it on a trusted network or behind a VPN, and add HTTPS with a reverse proxy before exposing it. Sessions are marked Secure when HTTPS is detected.

File previews are limited to common image, audio, video, PDF, and text formats; SVG is not rendered inline. The built-in text editor accepts common UTF-8 text files up to 1 MiB and rejects binary content.

## Layout

    main.go    routing, config, security headers
    auth.go    accounts, sessions, rate limiting
    stats.go   /proc and /sys readers
    docker.go  Docker Engine API client and container endpoints
    apps.go    app catalog and installer
    files.go   sandboxed file manager
    web/       dashboard (plain HTML, CSS, JS; embedded in the binary)
    apps/      built-in app definitions

## Next steps

Multi-user roles, app updates, backups, and live log streaming.
