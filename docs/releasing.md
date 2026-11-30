# Development commands and releases

English | [简体中文](releasing.zh-CN.md)

The Makefile in the repository root is the shared entry point for local development and GitHub Actions. The frontend still uses Node 26.13.1 and Bun 1.4.4; the backend uses Go 1.27.4. The exact versions are read from `app/frontend/.nvmrc`, `app/frontend/package.json`, and `app/backend/.go-version` respectively.

## Development and checks

`make start` / `stop` / `restart` / `status` / `logs` manage this project's Docker Compose services. In Compose, the backend trusts client addresses forwarded by the frontend proxy within the private network range (`VPN_TRUSTED_PROXIES`); this is for development only. The frontend is published on the console IP (asked on the first start, default `127.0.0.1`, saved in `.runtime/dev-access.env`, changed with `VPN_ACCESS_IP`) and port 3000 by default, and the backend host port is assigned dynamically; containers reach each other through the service name `backend:8080`. The stack also runs PostgreSQL 18 as the `database` service, on an internal network that only the backend joins and without a published port. The backend receives the same address as `VPN_ACCESS_IP` and `VPN_ACCESS_PORT` and answers only requests for it. `FRONTEND_PORT=0` picks a free port for the frontend, and `OPEN_BROWSER=false` stops the host browser from opening automatically.

While no administrator exists, `make start` prints a single-use setup link (valid for 15 minutes), opens it in the browser, and waits: it prints a new link whenever the current one expires and, once the administrator is created on the setup page, prints the next steps. `make setup-token` runs the same wait on its own, and `SETUP_WAIT=false` or `CI` skips it. The link carries the token in the URL fragment, which the browser never sends to the server; the page removes it from the address bar at once. Alternatively, run `make admin-create`: in a terminal you enter the username and password interactively; in a non-interactive environment a random password is generated automatically and the username defaults to `admin`. To generate one explicitly, use `make admin-create GENERATE_PASSWORD=1 USERNAME=admin`. This command uses the shell directly and does not depend on Python; all credentials are passed to the backend on standard input and never appear on the command line. Real accounts and sessions are stored in the `database-data` named volume, and rebuilding or stopping containers does not delete the data. The backend reads `master.key` from the `auth-data` volume and writes there only to create the key when the volume has none; an old `auth.sqlite` in that volume is no longer read or changed. The first `make start` writes two database passwords (the backend role's and the superuser's) and the database's access rules to `.runtime/compose/<project>/`, for example `.runtime/compose/veilpost-dev/` (`0644` files in a `0700` directory, never printed). The volume keeps the passwords it was created with, so keep the files. Backups must include both volumes and that directory; do not use `docker compose down -v` to clear development data. A development database created before web backups existed lacks the role's permission to lower error logging, which a restore needs; to restore a backup into such a stack, grant it once: `docker compose -p veilpost-dev exec database psql -U postgres -c "GRANT SET ON PARAMETER log_min_messages, log_min_error_statement TO veilpost"`.

Frontend source is mounted into the container with HMR support; after backend changes, run `make restart` to rebuild. The VPN deployment reference configuration in `docker/soft-router/` is not part of this stack.

## Production installation

A release installs as a Docker Compose stack of the backend, PostgreSQL, and a Caddy proxy, with the installer and the `veilpost` manager command; there is no binary deployment under a host service manager. [Install and operate Veilpost](install.md)

Run `veilpost-agent` directly on each node host. Register the node's signed APT package sources when enabling Docker Engine installation. [Node agent setup](../app/agent/README.md)

## Development administrator script

`make admin-create`, `make admin-reset-password`, and `make admin-reset-two-factor` run `scripts/admin-create.sh` against the development stack. For native development, point it at the backend binary, the data directory, and the native database with `VPN_API_BIN=/path/veilpost-api VPN_DATA_DIR=/path/data VPN_DATABASE_PORT=PORT VPN_DATABASE_PASSWORD_FILE=/path/database-password`; `make native-status` shows the port, and the password file is `.runtime/native/database-password`. The script does not need Python, Node, the Go SDK, or Make; generated credentials are saved in `.runtime/admin-credentials/`, and `VPN_CREDENTIALS_DIR` can point to another writable private directory. Account creation never resets an existing password. A production installation uses `veilpost admin-create` instead.

The random password is generated by the system [OpenSSL rand](https://docs.openssl.org/master/man1/openssl-rand/), which reads 32 random bytes and outputs 64 hexadecimal characters. The credential file has permissions `600` and its directory `700`, and the plaintext is not printed to the terminal; save it to a password manager and then delete the file.

When required commands are missing, the script reads `/etc/os-release` (or `/usr/lib/os-release`), installs OpenSSL/coreutils, checks again, and continues: Debian/Ubuntu use apt-get, the Fedora/RHEL family uses dnf/yum, Alpine uses apk, the Arch family uses pacman, and openSUSE/SLES use zypper. Only the packages for the missing tools are installed, without a full system upgrade or a change of package sources; on Arch the existing sync database is used, and if it is outdated the administrator must maintain the system first. Installation uses root or sudo, and non-interactive mode requires `sudo -n` to work; an unsupported distribution, insufficient permissions, tools still missing, or a failed installation all exit with a clear error and do not go on to create the account.

## Checks and packaging

```bash
make install
PLAYWRIGHT_CHANNEL=chrome make check
make build
make release VERSION=v0.1.0
```

Native checks need the pinned versions of Go, Node, and Bun, plus GNU Make, Python 3.11+, a C compiler, and Docker for the test database. `make test` and `make check` start one disposable PostgreSQL container for the run through `scripts/test-database.py`: the pinned image, running as the current user with its data on tmpfs, its port published on `127.0.0.1` only, and its password in a `0600` file under `.runtime/test-database/`. They remove it when the run ends, also after a failure or Ctrl+C. Each Go test creates and drops its own database there; without the wrapper the Go tests fail with a message that names it. `make -C app/backend test` uses the same wrapper, and `python3 scripts/test-database.py -- COMMAND` runs any other command against such a container. Browser tests use four workers by default, on port 4173 and a random backend port; they verify against the real Go service and PostgreSQL without API mocks, and each test server creates and drops its own database. Temporary test accounts, databases, and keys are destroyed after the tests finish. To install the browser for the first time, run `bunx playwright install chromium` in app/frontend. `make build` writes the frontend output to `dist/frontend/` in the repository root and produces `app/backend/bin/veilpost-api` and `app/agent/bin/veilpost-agent`.

On Linux with `flock`, use `make native-start`, `make native-stop`, `make native-restart`, `make native-status`, and `make native-logs` to manage the native stack. The Go backend controller calls the TypeScript frontend launcher under the same development lock. Use `make -C app/backend dev-start` and the corresponding `dev-stop`, `dev-restart`, `dev-status`, or `dev-logs` targets to manage just the backend. Native development uses a separate database from Compose: it runs PostgreSQL as the Docker container `veilpost-native-database`, keeps the data in the volume of the same name, publishes the port on `127.0.0.1` only, and keeps its two passwords and its access rules in `.runtime/native/`. The container and the volume carry a `veilpost.checkout` label, and native mode adopts, stops, or removes only those of this checkout. A start reports the backend ready only once `/api/ready` answers, and removes again a database container that it started when the start fails. The native backend reads `master.key` from `.runtime/backend-data/`. `native-stop` and `dev-stop` remove the container and keep the volume; when the process record points to a running backend that this checkout cannot prove it started (for example one of another checkout), they leave both that process and the database running. Stop the current stack before switching modes to free the frontend port.

## Release artifacts

Versions of the form `vMAJOR.MINOR.PATCH` are supported, including ones with a prerelease identifier such as `v0.1.0-rc.1`; leading zeros, paths, whitespace, and `+...` build metadata are not accepted.

`make release` needs Docker with Buildx and an image store that can export multi-platform images (the containerd image store, or a `docker-container` builder).

```text
dist/releases/v0.1.0/
  veilpost-v0.1.0-install.sh
  veilpost-v0.1.0-deploy.tar.gz
  veilpost-v0.1.0-agent-linux-amd64.tar.gz
  veilpost-v0.1.0-agent-linux-arm64.tar.gz
  manifest.json
  SHA256SUMS
dist/images/v0.1.0/
  veilpost-backend.oci.tar
  veilpost-proxy.oci.tar
```

- `veilpost-backend` and `veilpost-proxy` are built for `linux/amd64` and `linux/arm64` from `docker/backend/Dockerfile` and `docker/proxy/Dockerfile` into OCI archives with one multi-architecture index each. The base images are pinned by multi-architecture index digest; the build stages cross-compile on the build platform, so no emulation is needed. The backend runs as an unprivileged user and carries the version and commit (`veilpost-api --version`); the proxy is Caddy with the production frontend build.
- The deployment bundle holds `compose.yaml`, which pins the backend and proxy images by the digest of their index and the PostgreSQL image by its upstream index digest, `database-init.sh`, the `veilpost` manager script, `install.sh`, and the [installation guide](install.md) as `README.md`. `veilpost-VERSION-install.sh` is the same installer with the bundle's SHA-256: it downloads the bundle of its release and checks it before use.
- The two agent packages contain the CGO-free Linux `veilpost-agent` and its documentation, for use on node servers; they also carry the version and commit, shown by `./veilpost-agent version`.
- `manifest.json` records the version, commit, commit time, working tree state, the SHA-256 of each asset, and the repository and digest of each image; `SHA256SUMS` covers the four assets and the manifest.
- Archives use sorted files, fixed permissions, and the commit time, and carry no machine paths, file owners, or generation time; symbolic links are rejected. Image layers take the commit time as well.
- Only explicitly listed files are packaged, without `.env`, run records, copies of VPN configuration, or keys.

Images are published to `ghcr.io/OWNER/veilpost-backend` and `ghcr.io/OWNER/veilpost-proxy`, where `OWNER` is the lowercase owner of `GITHUB_REPOSITORY` (`wheakerd/veilpost` when unset); `VPN_IMAGE_NAMESPACE` sets another registry path.

Locally, preview assets can be built from an uncommitted working tree, but the manifest marks them `dirty: true` and the publish script refuses to upload them. CI packaging requires a clean working tree and a version tag pointing at the current HEAD. An existing output directory is never overwritten; to verify the same version again, specify other ignored directories, for example:

```bash
RELEASE_DIR=.runtime/release-preview IMAGE_DIR=.runtime/image-preview make release VERSION=v0.1.0-rc.1
```

To try a preview without a registry, load the archives with `docker load -i` and run the bundle's `install.sh`; the loaded images carry the digests that `compose.yaml` pins.

## GitHub Actions

### CI

`.github/workflows/ci.yml` runs on branch pushes, pull requests, and manual triggers, and is also reused by the release workflow. It uses Ubuntu 24.04, the toolchain versions pinned in the repository, and Playwright Chromium, and runs:

1. `make install` to install locked dependencies.
2. Install Chromium and the browser's system dependencies on the runner.
3. Check the workflows with a pinned version of actionlint.
4. `make check` and `make build`. The Go and browser tests run against a disposable PostgreSQL container, as locally; a later step fails if one is left behind.
5. On failure, keep the browser diagnostic artifacts for 7 days.
6. Smoke-test authentication and persistence against a disposable Compose stack (`scripts/compose-smoke.py`), including a database restart, `/api/ready` during a database outage, that only the backend reaches the database, the privileges of the database role, and the database container's hardening.
7. Build the production images, install them with `deploy/install.sh` as the disposable project `veilpost-ci-prod`, and check it with `scripts/production-smoke.py`, which runs only with `CI=true` and `VPN_COMPOSE_PROJECT=veilpost-ci-prod`, as `scripts/compose-smoke.py` runs only with `veilpost-ci` (a local run uses the same names for disposable projects): first-run setup with a setup token, the proxy's routing and security headers, reconfiguration after a proxy restart, that the host cannot reach the internal networks, the database (the `secrets/` layout, hardening, no published port, unreachable from the host and the proxy, the access rules loaded from the read-only file and limited to the database subnet, the superuser refused over TCP by those rules, the proxy unable to open a TCP connection to the database, an outage and a restart, and no password or rejected connection in the logs), and domain binding. For the domain test the script builds the test-only seeder `app/backend/tests/stack/seedcert` with Go, stores a certificate from a throwaway CA for `console.veilpost.test` through the database network while the backend is stopped, runs `veilpost bind-domain` and `unbind-domain`, and checks that `bind-domain` fails for an uncovered domain, HTTPS on port 443 only, that the proxy presents the seeded certificate (also after a proxy restart), HSTS, refused access by IP, the key kept off the proxy's files, `CERTIFICATE_IN_USE`, that `set-port` is refused while the domain is bound, and that `unbind-domain` restores access by IP. The CI `production` job installs Go to build the seeder. It needs port 443 free on `127.0.0.1`. On a host where port 443 answers although no process listens on it (for example, when a NAT redirect takes it), a local run can set `VPN_SMOKE_HTTPS_PORT=PORT`: the script then publishes the domain on that port of the disposable installation only, and reports that publishing port 443 was not exercised. Where a process listens on port 443, `veilpost bind-domain` refuses to bind, as it does on a real host, and the variable does not help. CI never sets it, and the shipped `veilpost` manager does not read it.
8. After removing `veilpost-ci-prod` (both installations use the same internal subnets), check web backups with `scripts/backup-smoke.py`, which runs only with `CI=true` and `VPN_COMPOSE_PROJECT=veilpost-ci-backup` and needs `VPN_BACKEND_IMAGE` and `VPN_PROXY_IMAGE`. It installs a console with `deploy/install.sh` into a new directory, completes setup, turns on two-step verification, stores a DNS provider credential and an app with a sensitive setting, downloads a backup through the proxy, and removes that installation with its volumes. It then installs a new console under the same project name, checks that a wrong passphrase and a damaged file are refused, restores the backup through the setup API, and checks that the old session is gone, that the administrator signs in with the old password and authenticator code, that the credential and the app are back, that a second restore is refused, and that sign-in still works after the backend restarts. It removes both installations and their volumes at the end, also after a failure; a local run uses the same project name and locally built images.

GitHub Actions discovers workflow YAML under `.github/workflows/`. On other CI platforms, install the pinned toolchains and Playwright Chromium in the runner, then run `make install`, `make check`, and `make build` from the repository root. Runners with Docker can add the disposable Compose smoke tests.

### Automatic release

`.github/workflows/release.yml` is triggered by pushing a `v*` tag; tags that do not match the version format above fail and are not published.

1. Reuse the full CI; packaging starts only after it passes.
2. From a clean checkout of the tagged commit, build the two image archives, the deployment bundle, the standalone installer, and the node agent for two architectures, and upload them as temporary Actions artifacts.
3. A separate publish job downloads the artifacts and checks again that the manifest, SHA-256, image digests, version, and tag commit are consistent.
4. It signs in to GitHub Container Registry and pushes each image archive with `skopeo copy --all --preserve-digests` under the version tag, then checks that the registry serves the built digest. A version tag that already holds another digest stops the release; one that already holds the same digest is left as it is.
5. The GitHub CLI creates the Release, attaches all six files (the four assets, `manifest.json`, and `SHA256SUMS`), and generates release notes. Versions with a suffix such as `-rc.1` are published as prereleases and are not marked Latest.

All external Actions are pinned to full commit SHAs, with the version recorded in a comment. The check and packaging jobs have only `contents: read`; only the publish job gets `contents: write` and `packages: write`, and only its registry sign-in and publish steps set `GH_TOKEN`. The workflow uses the `GITHUB_TOKEN` that GitHub provides automatically, so no personal access token is needed. The repository or organization must allow these Actions and the requested permissions.

GitHub creates the two packages as private on the first release. Make both public in the package settings (or give the installation hosts a registry login), otherwise `docker compose pull` on a host fails.

First commit the code and workflows and push the commit to the repository, then create and push the version tag:

```bash
git tag -a v0.1.0 -m "Release v0.1.0"
git push origin refs/tags/v0.1.0
```

The automation never creates or moves Git tags, never overwrites an existing Release, and never moves an image tag to another digest. The GitHub CLI first creates a draft, uploads the assets, and publishes it after they succeed; if an interrupted upload leaves a draft behind, review and clean up that failed draft manually before rerunning, so that no existing version is overwritten.

## Local pre-release verification

After building release assets on a clean, version-tagged commit, you can run a fully local pre-release check:

```bash
VERSION=v0.1.0 GITHUB_REPOSITORY=wheakerd/veilpost \
  python3 scripts/publish.py --dry-run
```

This command contacts neither the registry nor GitHub; it also checks the image archives against the manifest. An actual manual release uses `GITHUB_REPOSITORY=wheakerd/veilpost make publish VERSION=v0.1.0` and needs `skopeo` signed in to `ghcr.io` with permission to write the packages, plus a signed-in GitHub CLI or a `GH_TOKEN` with appropriate permissions; the remote tag must already exist.

Local checks do not prove that GitHub-hosted runners have run successfully, or that images reach the registry. The first remote release still requires checking the Actions results, the two packages, and the Release attachments after committing and pushing the workflows.
