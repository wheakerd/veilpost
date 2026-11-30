#!/bin/sh
# Veilpost installer: installs missing dependencies (Docker Engine with the
# Compose plugin, curl, openssl, tar), deploys the production Compose stack,
# and prints setup links until the first administrator exists.
# POSIX sh only; no Python, Node, Go SDK or Bash.
#
#   sh install.sh [--dir DIR] [--ip IP] [--port PORT|random]
#
# Without --ip or --port it asks in a terminal and otherwise uses 127.0.0.1
# and a random free port. VPN_SETUP_WAIT=false skips the setup wait.
set +x
set -eu
LC_ALL=C
export LC_ALL
umask 077

# Set by the release; empty in the repository. A released installer
# downloads the deployment bundle of its version and checks it against
# bundle_sha256; inside an unpacked bundle it uses the files beside it.
release_version=''
release_repository='wheakerd/veilpost'
bundle_sha256=''

fail() {
    printf 'ERROR: %s\n' "$*" >&2
    exit 1
}

effective_uid() {
    while read -r field real effective rest; do
        if [ "$field" = 'Uid:' ]; then
            printf '%s\n' "$effective"
            return
        fi
    done </proc/self/status
    return 1
}

as_root() {
    if [ "$(effective_uid)" = 0 ]; then
        "$@"
    elif command -v sudo >/dev/null 2>&1; then
        if [ -t 0 ]; then sudo -- "$@"; else sudo -n -- "$@"; fi
    else
        fail 'Installing missing software needs root or a working sudo; run the installer as root.'
    fi
}

# ---- Distribution and packages ----------------------------------------------

# package_manager ID ID_LIKE: the package manager of the distribution.
package_manager() {
    for distro in $1 $2; do
        case "$distro" in
        debian | ubuntu) echo apt-get && return ;;
        fedora | rhel | centos | rocky | almalinux | ol | amzn)
            if command -v dnf >/dev/null 2>&1; then echo dnf; else echo yum; fi
            return
            ;;
        alpine) echo apk && return ;;
        arch | manjaro) echo pacman && return ;;
        opensuse* | sles | sled | suse) echo zypper && return ;;
        esac
    done
    return 1
}

# docker_plan ID ID_LIKE: how Docker Engine and the Compose plugin are
# installed: "packages NAME..." from the distribution, or "repository OS
# NAME..." from Docker's official repository where the distribution has no
# Docker package with the Compose plugin.
docker_plan() {
    case "$1" in
    ubuntu) echo 'packages docker.io docker-compose-v2' && return ;;
    debian | raspbian) echo 'repository debian docker-ce docker-ce-cli containerd.io docker-compose-plugin' && return ;;
    fedora) echo 'packages moby-engine docker-compose' && return ;;
    rhel) echo 'repository rhel docker-ce docker-ce-cli containerd.io docker-compose-plugin' && return ;;
    centos | rocky | almalinux) echo 'repository centos docker-ce docker-ce-cli containerd.io docker-compose-plugin' && return ;;
    alpine) echo 'packages docker docker-cli-compose' && return ;;
    arch | manjaro) echo 'packages docker docker-compose' && return ;;
    opensuse* | sles) echo 'packages docker docker-compose' && return ;;
    esac
    case " $2 " in
    *' ubuntu '*) echo 'packages docker.io docker-compose-v2' && return ;;
    *' arch '*) echo 'packages docker docker-compose' && return ;;
    esac
    return 1
}

# compose_plan ID ID_LIKE: the Compose plugin alone, for a host that already
# has Docker Engine. Docker's own packages bring their own plugin.
compose_plan() {
    if command -v dpkg >/dev/null 2>&1 && dpkg -s docker-ce >/dev/null 2>&1; then
        echo 'packages docker-compose-plugin'
        return
    elif command -v rpm >/dev/null 2>&1 && rpm -q docker-ce >/dev/null 2>&1; then
        echo 'packages docker-compose-plugin'
        return
    fi
    set -- $(docker_plan "$1" "$2") || return 1
    case "$1" in
    repository) echo "repository $2 docker-compose-plugin" ;;
    *) eval "echo packages \${$#}" ;;
    esac
}

install_packages() {
    printf 'Installing with %s: %s\n' "$manager" "$*"
    case "$manager" in
    apt-get)
        as_root apt-get update || fail 'Updating the package lists failed.'
        as_root env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "$@" || fail 'Installing packages failed.'
        ;;
    dnf | yum) as_root "$manager" install -y "$@" || fail 'Installing packages failed.' ;;
    apk) as_root apk add --no-cache "$@" || fail 'Installing packages failed.' ;;
    # Never a partial or full system upgrade (-Syu).
    pacman) as_root pacman -S --needed --noconfirm "$@" || fail 'Installing packages failed; check the package database of this system.' ;;
    zypper) as_root zypper --non-interactive install --no-recommends "$@" || fail 'Installing packages failed.' ;;
    esac
}

# add_docker_repository OS: Docker's official package repository.
add_docker_repository() {
    printf 'Adding the Docker package repository for %s.\n' "$1"
    case "$manager" in
    apt-get)
        codename=${VERSION_CODENAME:-}
        [ -n "$codename" ] || fail 'VERSION_CODENAME is missing from os-release; install Docker Engine manually.'
        architecture=$(dpkg --print-architecture)
        as_root install -m 0755 -d /etc/apt/keyrings
        curl --proto '=https' --tlsv1.2 -fsSL "https://download.docker.com/linux/$1/gpg" | as_root tee /etc/apt/keyrings/docker.asc >/dev/null ||
            fail 'Downloading the Docker repository key failed.'
        as_root chmod a+r /etc/apt/keyrings/docker.asc
        printf 'deb [arch=%s signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/%s %s stable\n' \
            "$architecture" "$1" "$codename" | as_root tee /etc/apt/sources.list.d/docker.list >/dev/null
        ;;
    dnf | yum)
        curl --proto '=https' --tlsv1.2 -fsSL "https://download.docker.com/linux/$1/docker-ce.repo" | as_root tee /etc/yum.repos.d/docker-ce.repo >/dev/null ||
            fail 'Downloading the Docker repository definition failed.'
        ;;
    *) fail "Docker's repository is not supported with $manager." ;;
    esac
}

# apply_plan PLAN...: carry out a docker_plan or compose_plan result.
apply_plan() {
    kind=$1
    shift
    if [ "$kind" = repository ]; then
        add_docker_repository "$1"
        shift
    fi
    install_packages "$@"
}

start_docker() {
    if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
        as_root systemctl enable --now docker || fail 'Starting the Docker service failed.'
    elif command -v rc-update >/dev/null 2>&1; then
        as_root rc-update add docker default || :
        as_root rc-service docker start || fail 'Starting the Docker service failed.'
    fi
    attempt=0
    until as_root docker info >/dev/null 2>&1; do
        attempt=$((attempt + 1))
        [ "$attempt" -lt 30 ] || fail 'Docker does not answer; check `systemctl status docker`.'
        sleep 1
    done
}

read_os_release() {
    ID=''
    ID_LIKE=''
    VERSION_CODENAME=''
    if [ -r /etc/os-release ]; then
        . /etc/os-release
    elif [ -r /usr/lib/os-release ]; then
        . /usr/lib/os-release
    else
        fail 'Software is missing, and os-release does not name this Linux distribution.'
    fi
}

ensure_dependencies() {
    [ -r /proc/sys/kernel/ostype ] && IFS= read -r kernel </proc/sys/kernel/ostype && [ "$kernel" = Linux ] ||
        fail 'Veilpost runs on Linux.'
    for tool in awk sed grep od tr mktemp; do
        command -v "$tool" >/dev/null 2>&1 || fail "The basic tool $tool is missing; install it and run the installer again."
    done
    set --
    for tool in curl openssl tar; do
        command -v "$tool" >/dev/null 2>&1 || set -- "$@" "$tool"
    done
    need_docker=false
    need_compose=false
    if ! command -v docker >/dev/null 2>&1; then
        need_docker=true
    elif ! docker compose version >/dev/null 2>&1; then
        # The plugin check needs no access to the Docker daemon.
        need_compose=true
    fi
    if [ "$#" -eq 0 ] && [ "$need_docker" = false ] && [ "$need_compose" = false ]; then
        return 0
    fi
    read_os_release
    manager=$(package_manager "$ID" "${ID_LIKE:-}") || fail "Installing software on $ID is not supported; install Docker Engine with the Compose plugin, curl, openssl and tar, then run the installer again."
    command -v "$manager" >/dev/null 2>&1 || fail "The package manager $manager was not found."
    [ "$#" -eq 0 ] || install_packages "$@"
    if [ "$need_docker" = true ]; then
        plan=$(docker_plan "$ID" "${ID_LIKE:-}") || fail "Installing Docker on $ID is not supported; install Docker Engine with the Compose plugin and run the installer again."
        # shellcheck disable=SC2086
        apply_plan $plan
    elif [ "$need_compose" = true ]; then
        plan=$(compose_plan "$ID" "${ID_LIKE:-}") || fail "Installing the Compose plugin on $ID is not supported; install it and run the installer again."
        # shellcheck disable=SC2086
        apply_plan $plan
    fi
    hash -r
    for tool in curl openssl tar docker; do
        command -v "$tool" >/dev/null 2>&1 || fail "$tool is still missing after installation."
    done
    [ "$need_docker" = false ] || start_docker
    docker compose version >/dev/null 2>&1 || fail 'The Docker Compose plugin is still missing after installation.'
}

# ---- Deployment files --------------------------------------------------------

# locate_bundle: the directory with compose.yaml and veilpost, either beside
# this script or downloaded and checked for a released installer.
locate_bundle() {
    case "$0" in */*) script_parent=${0%/*} ;; *) script_parent=. ;; esac
    script_dir=$(CDPATH='' cd -- "$script_parent" && pwd -P)
    if [ -f "$script_dir/compose.yaml" ] && [ -f "$script_dir/veilpost" ] && [ -f "$script_dir/database-init.sh" ]; then
        bundle=$script_dir
        return
    fi
    [ -n "$release_version" ] && [ -n "$bundle_sha256" ] ||
        fail 'compose.yaml, database-init.sh and veilpost are not beside this installer; use the installer of a release.'
    work=$(mktemp -d)
    trap 'rm -rf "$work"' EXIT
    name="veilpost-$release_version-deploy.tar.gz"
    url="https://github.com/$release_repository/releases/download/$release_version/$name"
    printf 'Downloading %s...\n' "$url"
    curl --proto '=https' --tlsv1.2 -fsSL -o "$work/$name" "$url" || fail "Cannot download $url."
    set -- "$(openssl dgst -sha256 -r "$work/$name")"
    [ "${1%% *}" = "$bundle_sha256" ] || fail 'The downloaded bundle does not match the checksum of this installer.'
    mkdir "$work/bundle"
    tar -xzf "$work/$name" -C "$work/bundle"
    bundle=$work/bundle
    for file in compose.yaml veilpost database-init.sh; do
        [ -f "$bundle/$file" ] && [ ! -L "$bundle/$file" ] || fail "The bundle has no $file."
    done
}

ask() {
    printf '%s [%s]: ' "$1" "$2" >/dev/tty
    IFS= read -r answer </dev/tty || answer=''
    printf '%s\n' "${answer:-$2}"
}

interactive() { [ -t 0 ] && [ -t 1 ] && { [ -z "${CI:-}" ] || [ "${CI:-}" = false ]; }; }

choose_ip() {
    if [ -n "$requested_ip" ]; then
        check_ip "$requested_ip" || exit 1
        return
    fi
    if ! interactive; then
        printf '127.0.0.1\n'
        return
    fi
    while :; do
        answer=$(ask 'Console IP address (only this address will answer)' 127.0.0.1)
        check_ip "$answer" && return
    done
}

choose_port() {
    if [ -n "$requested_port" ]; then
        if [ "$requested_port" = random ]; then random_port; else check_port "$requested_port" || exit 1; fi
        return
    fi
    suggestion=$(random_port)
    if ! interactive; then
        printf '%s\n' "$suggestion"
        return
    fi
    while :; do
        answer=$(ask 'Console port' "$suggestion")
        check_port "$answer" && return
    done
}

safe_directory() {
    case "$1" in /*) ;; *) fail 'The installation directory must be an absolute path.' ;; esac
    case "$1" in *[!A-Za-z0-9._/-]* | */../* | */.. | */./* | */.) fail 'The installation directory may contain only letters, digits, ., _, - and /.' ;; esac
}

# install_command: /usr/local/bin/veilpost runs the manager of this installation.
install_command() {
    target=/usr/local/bin/veilpost
    if [ "$(effective_uid)" != 0 ] || [ ! -d /usr/local/bin ]; then
        printf 'Run the manager as %s/veilpost.\n' "$dir"
        return
    fi
    if [ -e "$target" ] && ! grep -q '^# Veilpost manager wrapper' "$target" 2>/dev/null; then
        printf '%s exists and is not a Veilpost wrapper; run the manager as %s/veilpost.\n' "$target" "$dir"
        return
    fi
    printf '#!/bin/sh\n# Veilpost manager wrapper (written by install.sh).\nexec %s "$@"\n' "'$dir/veilpost'" >"$target.new"
    chmod 755 "$target.new"
    mv -f "$target.new" "$target"
    printf 'Installed the manager command: veilpost\n'
}

# install_main is not called main: loading the manager defines its own main.
install_main() {
    install_dir=${VPN_INSTALL_DIR:-/opt/veilpost}
    requested_ip=${VPN_ACCESS_IP:-}
    requested_port=${VPN_ACCESS_PORT:-}
    new_project=${VPN_COMPOSE_PROJECT:-veilpost}
    # The database network of a new installation; saved in .env.
    requested_subnet=${VPN_DATABASE_SUBNET:-10.250.250.240/29}
    while [ "$#" -gt 0 ]; do
        case "$1" in
        --dir) [ "$#" -ge 2 ] || fail '--dir needs a directory.'; install_dir=$2; shift 2 ;;
        --ip) [ "$#" -ge 2 ] || fail '--ip needs an address.'; requested_ip=$2; shift 2 ;;
        --port) [ "$#" -ge 2 ] || fail '--port needs a port or random.'; requested_port=$2; shift 2 ;;
        -h | --help)
            sed -n '2,11s/^# \{0,1\}//p' "$0"
            return
            ;;
        *) fail "Unknown argument: $1 (see --help)" ;;
        esac
    done
    # The installation's .env becomes the only source of these settings.
    unset VPN_ACCESS_IP VPN_ACCESS_PORT VPN_ACCESS_DOMAIN VPN_ACCESS_IP_PORT VPN_DATABASE_SUBNET COMPOSE_PROJECT_NAME
    safe_directory "$install_dir"
    ensure_dependencies
    locate_bundle
    # One implementation of the access checks, Compose calls and setup wait.
    VEILPOST_LIB=1
    . "$bundle/veilpost"
    mkdir -p -- "$install_dir" 2>/dev/null || fail "Cannot create $install_dir; run the installer as root."
    [ -w "$install_dir" ] || fail "Cannot write to $install_dir; run the installer as root."
    dir=$(CDPATH='' cd -- "$install_dir" && pwd -P)
    chmod 755 "$dir"
    env_file=$dir/.env
    if [ -f "$env_file" ]; then
        printf 'Keeping the settings of the existing installation in %s.\n' "$dir"
        load_settings
    else
        valid_project "$new_project" || fail 'Invalid VPN_COMPOSE_PROJECT.'
        ip=$(choose_ip)
        port=$(choose_port)
        valid_subnet "$requested_subnet" || fail 'VPN_DATABASE_SUBNET must be an IPv4 range such as 10.250.250.240/29.'
        write_env "$new_project" "$ip" "$port" "$requested_subnet"
        load_settings
    fi
    # An existing database volume keeps its passwords; never replace them.
    require_existing_secrets
    install_files "$bundle"
    install_command
    printf 'Starting Veilpost on %s...\n' "$console"
    start_stack
    if uses_internal_ca; then
        printf 'HTTPS uses a certificate from the internal CA of this installation, so browsers warn once.\n'
        ca_fingerprint
    fi
    if [ "${VPN_SETUP_WAIT:-}" = false ]; then
        if setup_required; then printf 'No administrator exists yet: run `veilpost setup-token` for a setup link.\n'; fi
        return
    fi
    wait_for_setup || printf 'Setup is complete: an administrator account already exists. Sign in at %s/login.\n' "$console"
}

# The script tests load the functions with VEILPOST_LIB=1.
[ "${VEILPOST_LIB:-}" = 1 ] || install_main "$@"
