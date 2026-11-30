<div align="center">

# <img src="docs/assets/veilpost-icon.svg" width="32" height="32" alt=""> **Veilpost**

**A self-hosted console for multi-protocol VPN nodes.**

English | [简体中文](README.zh-CN.md)

[![CI status](https://github.com/wheakerd/veilpost/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/wheakerd/veilpost/actions/workflows/ci.yml)
[![Releases](https://img.shields.io/badge/Releases-4b4ee6?logo=github)](https://github.com/wheakerd/veilpost/releases)
[![Issues](https://img.shields.io/badge/Issues-41485b?logo=github)](https://github.com/wheakerd/veilpost/issues)
[![Pull requests](https://img.shields.io/badge/Pull%20requests-41485b?logo=github)](https://github.com/wheakerd/veilpost/pulls)

[Quick start](#quick-start) ·
[Console workflows](#console-workflows) ·
[Development stack](#run-and-maintain-the-development-stack) ·
[Develop and package](#develop-and-package) ·
[Documentation](#documentation)

![Veilpost promotional card with a wireframe globe](docs/assets/veilpost-card.png)

</div>

## Quick start

To run Veilpost on a Linux server, download the installer of a release and run it as root. It installs Docker if needed, starts the console, and prints a setup link for the first administrator. [Install and operate Veilpost](docs/install.md)

```bash
curl -fLO https://github.com/wheakerd/veilpost/releases/download/v0.1.0/veilpost-v0.1.0-install.sh
sudo sh veilpost-v0.1.0-install.sh
```

For local Compose development, you'll need Git, Docker with the Compose plugin, GNU Make, and Python 3.11 or newer.

```bash
git clone https://github.com/wheakerd/veilpost.git
cd veilpost
make start
```

`make start` builds the frontend and backend and waits for both services to be ready. On the first start it asks for the console IP address; press Enter to use `127.0.0.1`. While no administrator exists, it prints a single-use setup link and opens it in the browser. Create the administrator on that page; you are signed in at the default address, <http://127.0.0.1:3000>. A link expires after 15 minutes, and `make start` prints a new one until the administrator exists, then prints the next steps.

To create the administrator in the terminal instead, run `make admin-create`. For a random password, run `make admin-create GENERATE_PASSWORD=1 USERNAME=admin`; the command displays the credentials file path under `.runtime/admin-credentials/` by default. Save the password in your password manager and delete the file.

## Console workflows

### Enroll a VPN node

Open the console at an address the node can reach, using HTTPS for remote nodes. In **VPN nodes**, create an entry and run the displayed enrollment command on the node host. Enter the one-time token when prompted, then run `veilpost-agent run`. The node list shows its online status, last contact time, and agent version.

For an online node that has opted in, use **Install Docker** to choose a package source and track the installation. [Prepare node package sources](app/agent/README.md#docker-engine-on-node-hosts)

### Configure VPN software

In **Store**, enable Xray-core, Hysteria 2, or AmneziaWG from the built-in catalog. Open the app's page to edit and save its settings in the console.

### Request a TLS certificate

Add credentials in **DNS providers** that can manage records for your domains. Supported providers are Cloudflare, Alibaba Cloud DNS, Tencent Cloud DNSPod, and AWS Route 53.

In **Certificates**, enter the domains, select the credentials, and submit the request. Veilpost validates domains with ACME DNS-01 and renews certificates automatically. It uses Let's Encrypt by default and supports custom ACME directories.

On a production installation, a certificate also lets you serve the console at its own domain: `veilpost bind-domain DOMAIN` switches the console to `https://DOMAIN` on port 443 and closes access by IP, and `veilpost unbind-domain` restores it. [Domain binding](docs/install.md#domain-binding)

### Set up your account and interface

In **Account security**, enable TOTP two-step verification and save your recovery codes. In **Preferences**, choose a theme, vision mode, or interface language. Veilpost follows your browser's language by default and supports 简体中文, English, 繁體中文, and Русский.

### Back up and restore the console

With two-step verification on, **Account security** › **Backups** downloads one encrypted file with the console's data and `master.key`; it needs your password, an authenticator code, and a passphrase for that backup. To restore it, install a new console and choose **Restore from a backup instead** on its setup page; the accounts from the backup then sign in with their old passwords and authenticators. A backup never overwrites a console that is in use. [Backups](docs/install.md#backups)

## Run and maintain the development stack

| Task                                      | Command            |
| ----------------------------------------- | ------------------ |
| Show service status and the current URL   | `make status`      |
| View frontend and backend logs            | `make logs`        |
| Rebuild and restart after backend changes | `make restart`     |
| Stop the stack                            | `make stop`        |
| Print a new setup link                    | `make setup-token` |

Frontend changes appear through hot module replacement. Run `FRONTEND_PORT=0 make start` to pick a free host port. To open the browser manually, start with `OPEN_BROWSER=false make start`; `SETUP_WAIT=false make start` returns without waiting for setup. The console IP chosen on the first start is saved in `.runtime/dev-access.env`; `VPN_ACCESS_IP=<address> make start` changes it. The console answers only at that address and port. The development stack serves plain HTTP, so use an address other than loopback only on a trusted network.

Compose stores the console's data in PostgreSQL, in the `database-data` volume; the backend reads `master.key` from the `auth-data` volume. The database passwords are in `.runtime/compose/veilpost-dev/`. Stop the stack before backing up both volumes and that directory together.

### Recover administrator access

- Reset a forgotten password with `make admin-reset-password USERNAME=admin`.
- If you lose the authenticator and recovery codes, turn off two-step verification with `make admin-reset-two-factor USERNAME=admin`.

Replace `admin` with the account's username. Both commands revoke the account's existing sessions.

## Develop and package

Local checks use the repository's pinned Go, Node, and Bun versions, a C compiler, and Docker, which runs a disposable PostgreSQL for the tests. Install dependencies and Playwright Chromium, then run the checks.

```bash
make install
(cd app/frontend && bunx playwright install chromium)
make check
```

To run the browser tests with an installed Chrome, use `PLAYWRIGHT_CHANNEL=chrome make check`.

After installing dependencies, use `make native-start` and `make native-stop` for native debugging. Native mode uses a separate data directory and runs its own PostgreSQL container, `veilpost-native-database`. Stop the current stack before switching modes to free the default frontend port, 3000.

Run `make build` to generate the frontend assets and the `veilpost-api` and `veilpost-agent` binaries. `make release VERSION=v0.1.0` builds the backend and proxy images for Linux `amd64` and `arm64`, the installer and deployment bundle, and the node agent archives, with checksums, in `dist/releases/v0.1.0/` and `dist/images/v0.1.0/`. Pushing a version tag triggers the GitHub Actions release workflow, which runs CI, publishes the images to GitHub Container Registry, and then publishes the release.

## Documentation

| Topic                                   | Guides                                                                                                                            |
| --------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------- |
| Console, API server, and node agent     | [Frontend](app/frontend/README.md) · [Backend configuration and data](app/backend/README.md) · [Agent usage](app/agent/README.md) |
| Production installation and operation   | [Install and operate Veilpost](docs/install.md)                                                                                   |
| Toolchains, deployment packages, and CI | [Development and releases](docs/releasing.md)                                                                                     |
| VPN deployment references               | [Soft-router configurations](docker/soft-router/README.md) · [AmneziaWG node image](docker/node/amneziawg/README.md)              |
