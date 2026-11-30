"""Manage this project's development Compose stack without deleting its data."""
import ipaddress
import json
import os
import re
import secrets
import socket
import subprocess
import sys
import time
import webbrowser
from datetime import datetime, timezone
from urllib.request import ProxyHandler, build_opener
from tooling import ROOT, database_hba, private_directory, publish, publish_once

# The console IP chosen on the first start; the port is FRONTEND_PORT or 3000.
ACCESS_FILE = ROOT / '.runtime/dev-access.env'
DEFAULT_IP = '127.0.0.1'
DEFAULT_PORT = 3000
def compose_project():
    """The validated Compose project: VPN_COMPOSE_PROJECT or veilpost-dev."""
    project = os.environ.get('VPN_COMPOSE_PROJECT', 'veilpost-dev')
    if not re.fullmatch(r'[a-z0-9][a-z0-9_-]{0,62}', project):
        raise ValueError('Invalid VPN_COMPOSE_PROJECT')
    return project


def runtime_directory(project=None):
    """The project's directory for the files compose.yaml mounts (VPN_DEV_RUNTIME)."""
    return ROOT / '.runtime/compose' / (project or compose_project())


def database_files(directory=None):
    """Write the database files of the project's stack and return their directory.

    The superuser's and the backend role's passwords are written once, as
    0644 files inside a 0700 directory: the containers read them through
    their bind mounts whatever their user, and no other host user can reach
    them. They are never printed, and an existing one is never replaced,
    because the database volume keeps the passwords it was initialized with.
    The access rules (pg_hba.conf) are rewritten on every start.
    """
    directory = private_directory(directory or runtime_directory())
    for name in ('database-superuser-password', 'database-password'):
        publish_once(directory / name, secrets.token_urlsafe(32) + '\n', 0o644)
    # The development network has no fixed range.
    publish(directory / 'pg_hba.conf', database_hba('all'), 0o644)
    return directory


def check_ip(value):
    """Return value as a specific IP address of this host, or raise ValueError."""
    try:
        address = ipaddress.ip_address(value.strip())
    except ValueError:
        raise ValueError(f'Not an IP address: {value.strip()!r}') from None
    if address.is_unspecified or address.is_multicast or getattr(address, 'scope_id', None):
        raise ValueError(f'Use one IP address of this host, not {address}.')
    family = socket.AF_INET6 if address.version == 6 else socket.AF_INET
    with socket.socket(family, socket.SOCK_STREAM) as probe:
        try:
            probe.bind((str(address), 0))
        except OSError:
            raise ValueError(f'{address} is not an address of this host.') from None
    return str(address)


def check_port(value):
    if not re.fullmatch(r'[1-9][0-9]{0,4}', value) or int(value) > 65535:
        raise ValueError('FRONTEND_PORT must be 0 or a port from 1 to 65535.')
    return int(value)


def free_port(ip):
    """A port that nothing listens on now; Compose publishes the frontend there."""
    family = socket.AF_INET6 if ':' in ip else socket.AF_INET
    with socket.socket(family, socket.SOCK_STREAM) as probe:
        probe.bind((ip, 0))
        return probe.getsockname()[1]


def read_access(path=None):
    try:
        lines = (path or ACCESS_FILE).read_text().splitlines()
    except FileNotFoundError:
        return None
    for line in lines:
        if line.startswith('VPN_ACCESS_IP='):
            return line.split('=', 1)[1]
    return None


def write_access(ip, path=None):
    path = path or ACCESS_FILE
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(f'# Console IP of the development stack, chosen on the first start.\nVPN_ACCESS_IP={ip}\n')


def interactive():
    ci = bool(os.environ.get('CI')) and os.environ.get('CI') != 'false'
    return sys.stdin.isatty() and sys.stdout.isatty() and not ci


def ask_ip(read=input):
    """Ask for the console IP until a valid one is entered; empty means loopback."""
    while True:
        answer = read(f'Console IP address [{DEFAULT_IP}]: ').strip() or DEFAULT_IP
        try:
            return check_ip(answer)
        except ValueError as error:
            print(error)


def access(ask=False):
    """The (ip, port) the frontend is published on and the backend accepts.

    VPN_ACCESS_IP overrides the saved IP; without either, the first start asks
    for it in a terminal and uses loopback elsewhere. The choice is saved.
    """
    ip = os.environ.get('VPN_ACCESS_IP') or read_access()
    if ip:
        ip = check_ip(ip)
    elif ask and interactive():
        ip = ask_ip()
    else:
        ip = DEFAULT_IP
    if ask and read_access() != ip:
        write_access(ip)
    requested = os.environ.get('FRONTEND_PORT')
    if requested == '0':
        port = free_port(ip)
    elif requested:
        port = check_port(requested)
    else:
        port = DEFAULT_PORT
    return ip, port


def command(*arguments, capture=False, input=None, address=None):
    (ROOT / '.runtime/go-mod').mkdir(parents=True, exist_ok=True)
    project = compose_project()
    ip, port = address or access()
    env = dict(os.environ, LOCAL_UID=str(os.getuid()), LOCAL_GID=str(os.getgid()),
               VPN_ACCESS_IP=ip, VPN_ACCESS_PORT=str(port), VPN_DEV_RUNTIME=str(runtime_directory(project)))
    env.setdefault('GO_MODULE_CACHE_CONTEXT', str(ROOT / '.runtime/go-mod'))
    result = subprocess.run(['docker', 'compose', '-p', project, '-f', str(ROOT / 'compose.yaml'), *arguments],
                            cwd=ROOT, env=env, text=True, input=input, capture_output=capture, check=True)
    return result.stdout if capture else None


def endpoint(service, port):
    return 'http://' + command('port', service, str(port), capture=True).strip()


def frontend_url():
    """The console address in the browser: the published frontend port."""
    host, port = command('port', 'frontend', '3000', capture=True).strip().rsplit(':', 1)
    if ':' in host and not host.startswith('['):
        host = f'[{host}]'
    return f'http://{host}:{port}'


def read_json(url):
    with build_opener(ProxyHandler({})).open(url, timeout=5) as response:
        if response.status != 200:
            raise RuntimeError(f'{url} answered {response.status}.')
        return json.load(response)


def status():
    command('ps')
    # The database publishes no port; the backend's readiness includes it.
    for service, port in [('frontend', 3000), ('backend', 8080)]:
        address = endpoint(service, port)
        if read_json(address + '/api/ready').get('status') != 'ready':
            raise RuntimeError(f'{service} is not ready.')
        print(f'{service}: {address} (ready)')


def parse_event(line):
    """One JSON line of `veilpost-api setup-token --json`."""
    event = json.loads(line)
    if event.get('event') == 'complete':
        return event
    if event.get('event') == 'token' and isinstance(event.get('token'), str) and isinstance(event.get('expiresAt'), str):
        return event
    raise ValueError('Unexpected setup-token output.')


def expiry(event):
    return datetime.fromisoformat(event['expiresAt'].replace('Z', '+00:00'))


def issue_token():
    output = command('exec', '-T', 'backend', '/usr/local/bin/veilpost-api', 'setup-token', '--json', capture=True)
    lines = [line for line in output.splitlines() if line.strip()]
    if len(lines) != 1:
        raise ValueError('Unexpected setup-token output.')
    return parse_event(lines[0])


def setup_required(console):
    return read_json(console + '/api/auth/session').get('setupRequired') is True


def wait_for_setup(console, open_browser=False, poll=2, clock=lambda: datetime.now(timezone.utc)):
    """Print setup links until an administrator exists, renewing expired ones.

    Each link comes from a short `setup-token --json` run, so stopping this
    loop leaves no process behind in the container. Returns whether a link
    was printed (False when an administrator already existed).
    """
    try:
        event = issue_token()
    except KeyboardInterrupt:
        raise SystemExit(130) from None
    if event['event'] == 'complete':
        return False
    link = event.get('url') or console + '/setup#token=' + event['token']
    print(f'\nCreate the first administrator with this single-use link (valid until {expiry(event).astimezone():%H:%M:%S %Z}):\n  {link}')
    print('Waiting for the administrator; a new link is printed when this one expires. Press Ctrl+C to stop.')
    if open_browser:
        webbrowser.open(link, new=2)
    try:
        while True:
            time.sleep(poll)
            if not setup_required(console):
                break
            if clock() < expiry(event):
                continue
            event = issue_token()
            if event['event'] == 'complete':
                break
            link = event.get('url') or console + '/setup#token=' + event['token']
            print(f'\nThe previous link expired. New link (valid until {expiry(event).astimezone():%H:%M:%S %Z}):\n  {link}')
    except KeyboardInterrupt:
        print(f'\nStopped waiting. The last link stays valid until {expiry(event).astimezone():%H:%M:%S %Z}; run `make setup-token` for a new one.')
        raise SystemExit(130) from None
    print(f'\nThe administrator was created, and setup links are no longer valid.\n'
          f'Next steps:\n  1. Sign in at {console}/login.\n  2. Turn on two-step verification under Account security.')
    return True


def setup_hint(console):
    if setup_required(console):
        print('No administrator exists yet: run `make setup-token` for a setup link, or `make admin-create`.')


def start(action):
    address = access(ask=True)
    if not ipaddress.ip_address(address[0]).is_loopback:
        print(f'WARNING: the development stack serves plain HTTP on {address[0]}; '
              'passwords and sessions cross the network unencrypted.')
    database_files()
    args = ['up', '-d', '--build', '--wait', '--wait-timeout', '180']
    if action == 'restart': args.append('--force-recreate')
    command(*args, address=address)
    status()
    console = frontend_url()
    ci = bool(os.environ.get('CI')) and os.environ.get('CI') != 'false'
    browser = os.environ.get('OPEN_BROWSER') != 'false' and not ci
    if ci or os.environ.get('SETUP_WAIT') == 'false':
        setup_hint(console)
        opened_setup = False
    else:
        opened_setup = wait_for_setup(console, open_browser=browser)
    if browser and not opened_setup:
        webbrowser.open(console, new=2)


def admin_create():
    subprocess.run(['sh', str(ROOT / 'scripts/admin-create.sh')], cwd=ROOT, check=True)


def main(action):
    if action in ('start', 'restart'): start(action)
    elif action == 'stop': command('stop')
    elif action == 'status': status()
    elif action == 'logs': command('logs', '--tail', '60')
    elif action == 'setup-token':
        if not wait_for_setup(frontend_url()):
            print('Setup is complete: an administrator account already exists.')
    elif action == 'admin-create': admin_create()
    else: raise ValueError('Unknown Compose command.')


if __name__ == '__main__':
    try: main(sys.argv[1])
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
        print(f'ERROR: {error}', file=sys.stderr)
        sys.exit(1)
