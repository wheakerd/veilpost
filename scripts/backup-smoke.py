"""Stack test of web backups, restricted to the disposable CI project veilpost-ci-backup.

    CI=true VPN_COMPOSE_PROJECT=veilpost-ci-backup \\
    VPN_BACKEND_IMAGE=… VPN_PROXY_IMAGE=… python3 scripts/backup-smoke.py WORKDIR

It installs a console with deploy/install.sh into WORKDIR/source, completes
setup through the real API, turns on two-step verification, and stores
sealed data: a DNS provider credential and an installed app with a sensitive
setting. It downloads a backup through the proxy and removes that
installation with its volumes. It then installs a new console under the same
project name into WORKDIR/target (a new master.key, new database passwords,
a new port), restores the backup through the setup API with a new setup
token, and checks that the old session is gone, that the administrator signs
in with the old password and authenticator code (whose secret is sealed with
the old key), that the sealed data is back, that a second restore is
refused, and, after the backend restarts, that the key on disk is the
restored one.

The passwords, the passphrase, and the backup exist only in this process's
memory and are never printed.

It refuses to run as root (the installer would then write the global
/usr/local/bin/veilpost wrapper), and it takes ownership only of what it
proves is new: the project must have no containers, volumes, or networks,
and WORKDIR/source and WORKDIR/target must not exist. Only what it owns is
removed at the end, also after a failure or SIGTERM, and the removal is
verified.
"""
import base64
import hashlib
import hmac
import json
import os
from pathlib import Path
import secrets
import shutil
import signal
import struct
import subprocess
import sys
import time
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, Request, build_opener

PROJECT = 'veilpost-ci-backup'
if not __debug__:
    raise SystemExit('Run this test without python -O.')
if os.environ.get('CI') != 'true' or os.environ.get('VPN_COMPOSE_PROJECT') != PROJECT:
    raise SystemExit(f'This test only runs with CI=true and VPN_COMPOSE_PROJECT={PROJECT}, on disposable installations.')
if not os.environ.get('VPN_BACKEND_IMAGE') or not os.environ.get('VPN_PROXY_IMAGE'):
    raise SystemExit('Set VPN_BACKEND_IMAGE and VPN_PROXY_IMAGE to the locally built images.')
if len(sys.argv) != 2:
    raise SystemExit('Usage: backup-smoke.py WORKDIR')
if os.geteuid() == 0:
    raise SystemExit('Run this test as an ordinary user with Docker access, not as root.')

ROOT = Path(__file__).resolve().parent.parent
workdir = Path(sys.argv[1]).resolve()
source_dir, target_dir = workdir / 'source', workdir / 'target'
for directory in (source_dir, target_dir):
    if directory.exists():
        raise SystemExit(f'{directory} exists; this test only installs into new directories.')


def project_resources():
    """Containers, volumes, and networks that carry the project's label."""
    label = f'label=com.docker.compose.project={PROJECT}'
    found = []
    for command in (['ps', '-a', '-q'], ['volume', 'ls', '-q'], ['network', 'ls', '-q']):
        found += subprocess.run(['docker', *command, '--filter', label], check=True, text=True, capture_output=True).stdout.split()
    return found


if project_resources():
    raise SystemExit(f'The Compose project {PROJECT} already exists; this test only removes what it created. '
                     f'Inspect it and remove it with `docker compose -p {PROJECT} down --volumes` first.')
client = build_opener(ProxyHandler({}))
# What this run created and may therefore remove.
owned = {'project': False, 'directories': []}


def stop(signum, frame):
    raise SystemExit(f'Stopped by signal {signum}.')


signal.signal(signal.SIGTERM, stop)


class Console:
    """One installation: its directory, settings, and API."""

    def __init__(self, directory):
        self.directory = directory
        settings = dict(line.split('=', 1) for line in (directory / '.env').read_text().splitlines() if '=' in line and not line.startswith('#'))
        assert settings.get('COMPOSE_PROJECT_NAME') == PROJECT and settings.get('VPN_ACCESS_IP') == '127.0.0.1', 'unexpected installation'
        self.origin = f"http://127.0.0.1:{settings['VPN_ACCESS_PORT']}"

    def compose(self, *arguments):
        return subprocess.run(['docker', 'compose', '--project-directory', str(self.directory), '--env-file', str(self.directory / '.env'),
                               '-f', str(self.directory / 'compose.yaml'), '-p', PROJECT, *arguments],
                              check=True, text=True, capture_output=True).stdout

    def request(self, path, data=None, cookie=None, body=None, content_type='application/json', timeout=60):
        headers = {'Origin': self.origin, 'X-Requested-With': 'Veilpost'}
        if body is None and data is not None:
            body = json.dumps(data).encode()
        if body is not None:
            headers['Content-Type'] = content_type
        if cookie:
            # urllib never sends Secure cookies over HTTP; browsers do on loopback.
            headers['Cookie'] = cookie
        try:
            with client.open(Request(self.origin + path, data=body, headers=headers), timeout=timeout) as response:
                return response.status, response.headers, response.read()
        except HTTPError as error:
            return error.code, error.headers, error.read()

    def json(self, path, data=None, cookie=None, expect=200):
        status, headers, body = self.request(path, data, cookie)
        assert status == expect, f'{path} answered {status}: {body[:200]!r}'
        return headers, json.loads(body) if body else None

    def wait_ready(self):
        for _ in range(120):
            try:
                if self.request('/api/ready')[0] == 200:
                    return
            except (URLError, OSError):
                pass
            time.sleep(1)
        raise RuntimeError('The console did not answer through the proxy.')

    def setup_token(self):
        line = self.compose('exec', '-T', 'backend', '/usr/local/bin/veilpost-api', 'setup-token', '--json').strip()
        return json.loads(line)


def install(directory):
    owned['project'] = True
    directory.mkdir()
    owned['directories'].append(directory)
    env = dict(os.environ, VPN_SETUP_WAIT='false')
    subprocess.run(['sh', str(ROOT / 'deploy/install.sh'), '--dir', str(directory), '--ip', '127.0.0.1', '--port', 'random'],
                   check=True, env=env, cwd=ROOT, stdout=subprocess.DEVNULL)
    console = Console(directory)
    console.wait_ready()
    return console


def remove(console_dir):
    """Remove the project with its volumes, then the installation directory,
    each only when this run created it."""
    if not owned['project'] or console_dir not in owned['directories']:
        return
    if (console_dir / 'compose.yaml').exists():
        subprocess.run(['docker', 'compose', '--project-directory', str(console_dir), '--env-file', str(console_dir / '.env'),
                        '-f', str(console_dir / 'compose.yaml'), '-p', PROJECT, 'down', '--volumes', '--remove-orphans'],
                       check=False, capture_output=True)
    subprocess.run(['docker', 'compose', '-p', PROJECT, 'down', '--volumes', '--remove-orphans'], check=False, capture_output=True)
    shutil.rmtree(console_dir, ignore_errors=True)


class Authenticator:
    """RFC 6238 codes. Each time step is accepted once, so every code comes
    from a later step than the one before, waiting for it when needed."""

    def __init__(self, secret):
        self.key = base64.b32decode(secret + '=' * (-len(secret) % 8))
        self.last = None

    def code(self):
        step = int(time.time()) // 30 - 1
        if self.last is not None and step <= self.last:
            step = self.last + 1
            # The server accepts one step ahead of its clock at most.
            while int(time.time()) // 30 + 1 < step:
                time.sleep(1)
        self.last = step
        digest = hmac.new(self.key, struct.pack('>Q', step), hashlib.sha1).digest()
        offset = digest[-1] & 15
        return f"{(struct.unpack('>I', digest[offset:offset + 4])[0] & 0x7fffffff) % 1_000_000:06d}"


def cookie_of(headers):
    value = headers['Set-Cookie']
    assert 'HttpOnly' in value and 'Secure' in value, 'session cookie flags'
    return value.split(';', 1)[0]


def multipart(parts):
    boundary = 'veilpost-' + secrets.token_hex(16)
    body = b''
    for name, value, filename in parts:
        disposition = f'form-data; name="{name}"' + (f'; filename="{filename}"' if filename else '')
        body += f'--{boundary}\r\nContent-Disposition: {disposition}\r\n'.encode()
        if filename:
            body += b'Content-Type: application/octet-stream\r\n'
        body += b'\r\n' + value + b'\r\n'
    body += f'--{boundary}--\r\n'.encode()
    return body, f'multipart/form-data; boundary={boundary}'


def restore(console, token, passphrase, backup):
    body, content_type = multipart([('token', token.encode(), None), ('passphrase', passphrase.encode(), None),
                                    ('backup', backup, 'veilpost-backup.age')])
    return console.request('/api/auth/setup/restore', body=body, content_type=content_type, timeout=300)


def sign_in(console, username, password, authenticator):
    headers, session = console.json('/api/auth/login', {'username': username, 'password': password})
    assert session['status'] == 'mfa_required', 'two-step verification must be required'
    challenge = cookie_of(headers)
    headers, session = console.json('/api/auth/verify', {'method': 'totp', 'code': authenticator.code()}, challenge)
    assert session['status'] == 'authenticated' and session['user']['username'] == username, 'sign-in with the restored authenticator'
    return cookie_of(headers)


try:
    workdir.mkdir(parents=True, exist_ok=True)
    username, password = 'backup_' + secrets.token_hex(6), secrets.token_urlsafe(32)
    passphrase, provider_token, app_secret = secrets.token_urlsafe(24), secrets.token_urlsafe(24), secrets.token_urlsafe(16)

    # ---- The source console -------------------------------------------------
    source = install(source_dir)
    _, session = source.json('/api/auth/session')
    assert session.get('setupRequired') is True, 'Refusing to modify a non-empty installation'
    event = source.setup_token()
    headers, session = source.json('/api/auth/setup', {'token': event['token'], 'username': username, 'password': password})
    cookie = cookie_of(headers)
    _, pending = source.json('/api/auth/two-factor/setup', {'password': password}, cookie)
    authenticator = Authenticator(pending['secret'])
    headers, enabled = source.json('/api/auth/two-factor/enable', {'setupId': pending['setupId'], 'code': authenticator.code()}, cookie)
    assert enabled['user']['twoFactorEnabled'] is True
    cookie = cookie_of(headers)
    _, created = source.json('/api/dns-credentials', {'name': 'backup smoke', 'provider': 'cloudflare',
                                                      'secrets': {'apiToken': provider_token}, 'password': password}, cookie, expect=201)
    credential = created['credential']
    source.json('/api/apps/hysteria2/install', {}, cookie)
    _, settings = source.json('/api/apps/hysteria2/settings', {'values': {'obfuscation': 'salamander'},
                                                               'secrets': {'salamanderPassword': app_secret}}, cookie)
    assert settings['secrets'].get('salamanderPassword') is True, 'the sensitive app setting is stored'

    # Without a valid authenticator code nothing is created: a code that is
    # not six digits can never match a time step.
    status, _, body = source.request('/api/backups', {'password': password, 'code': '00000a', 'passphrase': passphrase}, cookie)
    assert status in (400, 403) and b'"code"' in body, f'backup without a valid code answered {status}'
    status, headers, backup = source.request('/api/backups', {'password': password, 'code': authenticator.code(), 'passphrase': passphrase},
                                             cookie, timeout=300)
    assert status == 200, f'backup answered {status}'
    assert headers['Content-Type'] == 'application/octet-stream' and headers['Cache-Control'] == 'no-store', 'download headers'
    assert headers['Content-Disposition'].startswith('attachment; filename="veilpost-backup-'), 'download name'
    assert backup.startswith(b'age-encryption.org/v1\n-> scrypt '), 'an age file with one passphrase recipient'
    assert password.encode() not in backup and provider_token.encode() not in backup, 'the file is encrypted'
    old_cookie = cookie
    print(f'Source console: backup of {len(backup)} bytes downloaded through the proxy.')

    remove(source_dir)
    assert not source_dir.exists(), 'the source installation directory is gone'
    assert not subprocess.run(['docker', 'volume', 'ls', '-q', '--filter', f'label=com.docker.compose.project={PROJECT}'],
                              check=True, text=True, capture_output=True).stdout.strip(), 'the source volumes are gone'

    # ---- A new installation, restored ----------------------------------------
    target = install(target_dir)
    _, session = target.json('/api/auth/session')
    assert session.get('setupRequired') is True, 'the new installation is empty'
    token = target.setup_token()['token']
    # A wrong passphrase and a damaged file change nothing.
    status, _, body = restore(target, token, 'not-the-backup-passphrase', backup)
    assert status == 400 and json.loads(body)['code'] == 'BACKUP_PASSPHRASE_INVALID', f'wrong passphrase: {status} {body!r}'
    damaged = bytearray(backup)
    damaged[-40] ^= 1
    status, _, body = restore(target, token, passphrase, bytes(damaged))
    assert status == 400 and json.loads(body)['code'] == 'BACKUP_INVALID', f'damaged file: {status} {body!r}'
    assert target.json('/api/auth/session')[1].get('setupRequired') is True, 'a refused restore left the console empty'

    status, _, body = restore(target, token, passphrase, backup)
    assert status == 200, f'restore answered {status}: {body[:200]!r}'
    restored = json.loads(body)
    assert restored['schemaVersion'] >= 1 and restored['createdAt'], restored
    print('New console: restored through the setup API.')

    _, session = target.json('/api/auth/session', cookie=old_cookie)
    assert session['status'] == 'anonymous' and not session.get('setupRequired'), 'sessions are not restored'
    assert target.setup_token().get('event') == 'complete', 'setup is complete after a restore'
    status, _, body = restore(target, token, passphrase, backup)
    assert status == 409 and json.loads(body)['code'] == 'SETUP_COMPLETE', f'second restore: {status} {body!r}'

    cookie = sign_in(target, username, password, authenticator)
    _, listed = target.json('/api/dns-credentials', cookie=cookie)
    assert [(item['id'], item['name']) for item in listed['credentials']] == [(credential['id'], 'backup smoke')], 'credentials restored'
    _, settings = target.json('/api/apps/hysteria2/settings', cookie=cookie)
    assert settings['secrets'].get('salamanderPassword') is True and settings['values'].get('obfuscation') == 'salamander', 'app restored'

    # A restarted backend reads master.key from its volume: the restored key
    # must open the TOTP secret there too.
    target.compose('restart', 'backend')
    target.wait_ready()
    sign_in(target, username, password, authenticator)
    print('New console: sign-in with the restored password and authenticator works, also after a backend restart.')
finally:
    # Ignore further signals while cleaning up, so the removal finishes.
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    signal.signal(signal.SIGINT, signal.SIG_IGN)
    remove(source_dir)
    remove(target_dir)
    try:
        workdir.rmdir()
    except OSError:
        pass
    left = [str(path) for path in owned['directories'] if path.exists()] + (project_resources() if owned['project'] else [])
    if left:
        raise SystemExit(f'The test could not remove everything it created: {left}')
print('Backup stack test passed, and its installations were removed.')
