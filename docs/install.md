# Install and operate Veilpost

English | [简体中文](install.zh-CN.md)

Veilpost runs on a Linux host as a Docker Compose stack of two containers: `backend` (the `veilpost-api` service and its SQLite data) and `proxy` (Caddy with the console's static files). The proxy publishes the only port; the backend configures it through Caddy's admin API on an internal network. Neither container mounts the Docker socket.

## Install

Each release provides `veilpost-VERSION-install.sh`. Download it for the version you want and run it as root:

```bash
curl -fLO https://github.com/wheakerd/veilpost/releases/download/v0.1.0/veilpost-v0.1.0-install.sh
sudo sh veilpost-v0.1.0-install.sh
```

The installer:

1. Installs only what is missing: Docker Engine with the Compose plugin, `curl`, `openssl`, and `tar`. It reads `/etc/os-release` and uses the distribution's packages (Ubuntu, Fedora, Alpine, Arch, openSUSE) or Docker's official repository (Debian, RHEL, CentOS Stream, Rocky Linux, AlmaLinux). It never upgrades the whole system, and it stops with an error on other distributions or without root or `sudo`.
2. Downloads the deployment bundle of its release (`veilpost-VERSION-deploy.tar.gz`) and checks its SHA-256 before using it.
3. Creates the installation directory (default `/opt/veilpost`) and asks for the console IP address (default `127.0.0.1`) and port (default: a random free port from 10000–32767). It writes them to `/opt/veilpost/.env` with mode `0600`.
4. Pulls the images, which the released `compose.yaml` pins by digest, starts the stack, and installs the `veilpost` command in `/usr/local/bin`.
5. While no administrator exists, prints a single-use setup link (valid for 15 minutes) and waits; it prints a new link when one expires. Open the link, create the administrator, and turn on two-step verification under **Account security**.

Without a terminal, the installer uses `127.0.0.1` and a random port. The options `--dir DIR`, `--ip IP`, and `--port PORT` (or `--port random`) answer the questions in advance; `VPN_SETUP_WAIT=false` returns without waiting for setup. Ctrl+C stops waiting; the last link stays valid until it expires, and `veilpost setup-token` prints a new one.

To install without downloading during installation, download the bundle and `SHA256SUMS` of the release, check them, unpack the bundle, and run its `install.sh`:

```bash
sha256sum --ignore-missing --check SHA256SUMS
mkdir veilpost-deploy && tar -xzf veilpost-v0.1.0-deploy.tar.gz -C veilpost-deploy
sudo sh veilpost-deploy/install.sh
```

Running an installer again on an existing installation keeps its settings and data and installs that release's deployment files.

## Access address

The console answers only at the configured address, and only to requests for it:

| Console IP       | Address                 | Certificate                      |
| ---------------- | ----------------------- | -------------------------------- |
| Loopback address | `http://127.0.0.1:PORT` | None                             |
| Any other IP     | `https://IP:PORT`       | Internal CA of this installation |

For a loopback address, reach the console from another computer through an SSH tunnel on the same local port, because the console accepts only its own address: `ssh -L PORT:127.0.0.1:PORT host`, then open `http://127.0.0.1:PORT`.

On any other IP address, the proxy creates a private certificate authority in its data volume and issues the certificate for the IP itself. Browsers warn once, because they do not know this authority. Compare the warning with `veilpost ca-fingerprint`, which prints the SHA-256 fingerprint of the root certificate, before you continue. A new installation creates a new authority.

Change the address with `veilpost set-ip IP` or `veilpost set-port PORT` (`random` picks a free port). Both rewrite `.env` and recreate the containers. The installer and `set-ip` accept IPv4 addresses that belong to this host.

## Manager command

| Command                                    | Purpose                                                             |
| ------------------------------------------ | ------------------------------------------------------------------- |
| `veilpost status`                          | Containers, the console address, and whether it answers             |
| `veilpost logs [-f] [backend\|proxy]`      | Recent logs                                                         |
| `veilpost start` / `stop` / `restart`      | Start, stop, or restart the stack                                   |
| `veilpost setup-token`                     | Print setup links until the first administrator exists              |
| `veilpost admin-create [USERNAME]`         | Create an administrator in the terminal                             |
| `veilpost admin-reset-password USERNAME`   | Replace a forgotten password and revoke the account's sessions      |
| `veilpost admin-reset-two-factor USERNAME` | Remove lost two-step verification and revoke the account's sessions |
| `veilpost set-ip IP`                       | Serve the console on another IP address of this host                |
| `veilpost set-port PORT\|random`           | Serve the console on another port                                   |
| `veilpost ca-fingerprint`                  | Fingerprint of the internal CA (non-loopback IP only)               |
| `veilpost upgrade VERSION`                 | Install the deployment files and images of another release          |
| `veilpost version`                         | The installed release                                               |

The administrator commands read the password from the terminal without echo, or as one line of standard input; it never appears in arguments or environment variables. Usernames are 3–64 ASCII letters, digits, dots, underscores, or hyphens; passwords are at least 12 characters. The backend operations run as `veilpost-api` commands inside the backend container.

`veilpost upgrade v0.2.0` downloads that release's bundle, checks it against the release's `SHA256SUMS`, replaces `compose.yaml` and the `veilpost` script, pulls the pinned images, and recreates the stack. `.env` and the data volumes stay.

## Files and data

| Path or volume        | Content                                                                                    |
| --------------------- | ------------------------------------------------------------------------------------------ |
| `/opt/veilpost/.env`  | `COMPOSE_PROJECT_NAME`, `VPN_ACCESS_IP`, `VPN_ACCESS_PORT`; mode `0600`                    |
| `compose.yaml`        | The stack, with both images pinned by digest                                               |
| `veilpost`            | The manager script                                                                         |
| `proxy-ca.crt`        | Public copy of the internal CA's root certificate, used by `veilpost` to check the console |
| `backend-data` volume | SQLite database and `master.key`                                                           |
| `proxy-data` volume   | The internal CA and the proxy's certificates                                               |

Back up the `backend-data` volume with the stack stopped (`veilpost stop`); the database and `master.key` belong together. Never run `docker compose down -v` on the installation: it deletes both volumes.

The containers use the internal network `10.250.250.248/29`. If it collides with a network of the host, set `VPN_CONTROL_SUBNET`, `VPN_PROXY_ADDRESS`, and `VPN_BACKEND_ADDRESS` (both addresses inside the range) in `.env`, then run `docker compose down` in `/opt/veilpost` (never with `-v`) and `veilpost start`.

The backend makes outbound requests only for certificates (ACME and the DNS provider APIs). [Backend configuration and data](../app/backend/README.md)
