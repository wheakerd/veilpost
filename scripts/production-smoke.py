"""Smoke test of an installed production stack, restricted to the disposable CI installation.

Completes first-run setup through the real setup API with a token from
`veilpost-api setup-token`, checks the proxy's routing and headers, restarts
the proxy so the backend must push its configuration again, and confirms
that the session survived and that the host cannot reach the admin API.
"""
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import time
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, Request, build_opener

project = os.environ.get('VPN_COMPOSE_PROJECT', '')
if os.environ.get('CI') != 'true' or project in ('', 'veilpost'):
    raise SystemExit('This test only runs with CI=true on a disposable installation named by VPN_COMPOSE_PROJECT.')

directory = Path(sys.argv[1]).resolve()
settings = dict(line.split('=', 1) for line in (directory / '.env').read_text().splitlines() if '=' in line and not line.startswith('#'))
assert settings['COMPOSE_PROJECT_NAME'] == project, 'Refusing to test another installation'
assert settings['VPN_ACCESS_IP'] == '127.0.0.1', 'The CI installation serves loopback HTTP'
console = f"http://127.0.0.1:{settings['VPN_ACCESS_PORT']}"
client = build_opener(ProxyHandler({}))


def compose(*arguments, capture=True):
    return subprocess.run(['docker', 'compose', '--project-directory', str(directory), '--env-file', str(directory / '.env'),
                           '-f', str(directory / 'compose.yaml'), '-p', settings['COMPOSE_PROJECT_NAME'], *arguments],
                          check=True, text=True, capture_output=capture).stdout


def request(path, data=None, cookie=None, host=None):
    """One request through the proxy; returns status, headers and the parsed body."""
    headers = {'Origin': console, 'Content-Type': 'application/json', 'X-Requested-With': 'Veilpost'}
    if cookie:
        # urllib never sends Secure cookies over HTTP; browsers do on loopback.
        headers['Cookie'] = cookie
    if host:
        headers['Host'] = host
    body = None if data is None else json.dumps(data).encode()
    try:
        with client.open(Request(console + path, data=body, headers=headers), timeout=5) as response:
            return response.status, response.headers, response.read()
    except HTTPError as error:
        return error.code, error.headers, error.read()


def wait_ready():
    for _ in range(60):
        try:
            if request('/api/ready')[0] == 200:
                return
        except (URLError, OSError):
            pass
        time.sleep(1)
    raise RuntimeError('The console did not answer through the proxy.')


wait_ready()
status, _, body = request('/api/auth/session')
assert json.loads(body).get('setupRequired') is True, 'Refusing to modify a non-empty installation'

event = json.loads(compose('exec', '-T', 'backend', '/usr/local/bin/veilpost-api', 'setup-token', '--json').strip())
assert event['event'] == 'token' and event['url'].startswith(console + '/setup#token='), 'Unexpected setup link'
status, _, body = request('/api/auth/setup/check', {'token': event['token']})
assert status == 200 and 'expiresAt' in json.loads(body), f'setup check answered {status}'
username, password = 'smoke_' + secrets.token_hex(6), secrets.token_urlsafe(32)
status, headers, body = request('/api/auth/setup', {'token': event['token'], 'username': username, 'password': password})
assert status == 200 and json.loads(body)['status'] == 'authenticated', f'setup answered {status}'
cookie = headers['Set-Cookie'].split(';', 1)[0]
assert 'Secure' in headers['Set-Cookie'] and 'HttpOnly' in headers['Set-Cookie'], 'Session cookie flags'
assert json.loads(request('/api/auth/session', cookie=cookie)[2])['user']['username'] == username

status, headers, body = request('/settings/security')
assert status == 200 and b'id="root"' in body, 'History fallback'
for name, value in (('X-Content-Type-Options', 'nosniff'), ('X-Frame-Options', 'DENY'), ('Referrer-Policy', 'no-referrer')):
    assert headers[name] == value, f'{name} header'
assert "frame-ancestors 'none'" in headers['Content-Security-Policy'] and 'Server' not in headers
assert request('/', host='console.example')[0] == 421, 'Other hosts are refused by the proxy'
assert request('/api/auth/session', host='127.0.0.1:1')[0] == 421, 'Other hosts are refused by the backend'

# After a proxy restart Caddy holds only its bootstrap configuration until
# the backend notices and pushes the full one again.
compose('restart', 'proxy')
wait_ready()
assert json.loads(request('/api/auth/session', cookie=cookie)[2])['user']['username'] == username

for address, port in (('10.250.250.250', 2019), ('10.250.250.251', 8080)):
    with socket.socket() as probe:
        probe.settimeout(2)
        assert probe.connect_ex((address, port)) != 0, f'The host reached {address}:{port} on the control network'
request('/api/auth/logout', {}, cookie=cookie)
print('PASS: setup link, session, proxy routing and headers, reconfiguration after a proxy restart, closed control network')
