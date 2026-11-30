"""Smoke test of an installed production stack, restricted to the disposable CI installation.

Completes first-run setup through the real setup API with a token from
`veilpost-api setup-token`, checks the proxy's routing and headers, restarts
the proxy so the backend must push its configuration again, and confirms
that the session survived and that the host cannot reach the admin API.

It checks the PostgreSQL container: its password file under secrets/, its
hardening, that it publishes no port and that neither the host nor the
proxy reaches it, that only the backend's subnet may sign in, that
/api/ready reports its outage, that data survives its restart, and that no
log holds the password.

It then binds a reserved test domain with `veilpost bind-domain`: the
test-only seeder in app/backend/tests/stack/seedcert writes a certificate
from a throwaway CA into the stopped backend's database, and the domain must
be served only over HTTPS on port 443 with that certificate, HSTS, and no
access by IP, until `veilpost unbind-domain` restores the IP address.
It needs Go to build the seeder, and port 443 free on 127.0.0.1.

VPN_SMOKE_HTTPS_PORT=PORT is only for a local run on a host where port 443
answers but nothing listens on it (for example a NAT redirect); where a
process listens on 443, `veilpost bind-domain` refuses, as it should. This
script then edits the copied compose.yaml of the disposable installation so
that the bound domain is published on 127.0.0.1:PORT, and says that
publishing 443 itself was not exercised. The client still sends the domain
as Host and SNI. CI never sets it, and the shipped manager knows nothing of
it.
"""
import base64
import hashlib
import http.client
import io
import json
import os
from pathlib import Path
import secrets
import socket
import ssl
import subprocess
import sys
import re
import tarfile
import tempfile
import time
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, Request, build_opener

project = os.environ.get('VPN_COMPOSE_PROJECT', '')
# Unconditional checks: `assert` disappears under python -O, and the checks
# below are assertions, so such a run is refused.
if not __debug__:
    raise SystemExit('Run this test without python -O.')
if os.environ.get('CI') != 'true' or project != 'veilpost-ci-prod':
    raise SystemExit('This test only runs with CI=true and VPN_COMPOSE_PROJECT=veilpost-ci-prod, on a disposable installation.')

directory = Path(sys.argv[1]).resolve()
settings = dict(line.split('=', 1) for line in (directory / '.env').read_text().splitlines() if '=' in line and not line.startswith('#'))
if settings.get('COMPOSE_PROJECT_NAME') != project:
    raise SystemExit('Refusing to test another installation: its COMPOSE_PROJECT_NAME is not VPN_COMPOSE_PROJECT.')
if settings.get('VPN_ACCESS_IP') != '127.0.0.1':
    raise SystemExit('The disposable installation must serve 127.0.0.1.')
# Every Docker name below comes from the verified installation.
project_name = settings['COMPOSE_PROJECT_NAME']
console = f"http://127.0.0.1:{settings['VPN_ACCESS_PORT']}"
client = build_opener(ProxyHandler({}))


def compose(*arguments, capture=True):
    return subprocess.run(['docker', 'compose', '--project-directory', str(directory), '--env-file', str(directory / '.env'),
                           '-f', str(directory / 'compose.yaml'), '-p', project_name, *arguments],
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

# ---- Database ---------------------------------------------------------------

secrets_dir = directory / 'secrets'
password_file = secrets_dir / 'database-password'
superuser_file = secrets_dir / 'database-superuser-password'
assert secrets_dir.stat().st_mode & 0o777 == 0o700, 'secrets/ is private'
assert sorted(path.name for path in secrets_dir.iterdir()) == ['database-password', 'database-superuser-password'], 'secrets/ content'
for path in (password_file, superuser_file):
    assert path.stat().st_mode & 0o777 == 0o644 and re.fullmatch(r'[0-9a-f]{64}\n', path.read_text()), f'{path.name} format'
assert password_file.read_text() != superuser_file.read_text(), 'The superuser has its own password'
database = compose('ps', '-q', 'database').strip()
inspected = json.loads(subprocess.run(['docker', 'inspect', database], check=True, text=True, capture_output=True).stdout)[0]
host_config = inspected['HostConfig']
assert inspected['Config']['User'] == '70:70' and host_config['ReadonlyRootfs'] is True and host_config['CapDrop'] == ['ALL'], host_config
assert 'no-new-privileges:true' in host_config['SecurityOpt'] and not host_config.get('PortBindings'), host_config
assert subprocess.run(['docker', 'port', database], check=True, text=True, capture_output=True).stdout.strip() == '', 'database port'
networks = inspected['NetworkSettings']['Networks']
assert list(networks) == [f'{project_name}_database'], networks
database_ip = next(iter(networks.values()))['IPAddress']
with socket.socket() as probe:
    probe.settimeout(2)
    assert probe.connect_ex((database_ip, 5432)) != 0, f'The host reached the database at {database_ip}'
# The proxy is not on the database network and cannot open a TCP connection
# to it; the same probe does reach the backend on the control network.
proxy = compose('ps', '-q', 'proxy').strip()
proxy_networks = json.loads(subprocess.run(['docker', 'inspect', '--format', '{{json .NetworkSettings.Networks}}', proxy], check=True,
                                           text=True, capture_output=True).stdout)
assert f'{project_name}_database' not in proxy_networks, proxy_networks


def proxy_connects(address, port):
    return compose_status('exec', '-T', 'proxy', 'nc', '-z', '-w', '2', address, str(port)) == 0


def compose_status(*arguments):
    return subprocess.run(['docker', 'compose', '--project-directory', str(directory), '--env-file', str(directory / '.env'),
                           '-f', str(directory / 'compose.yaml'), '-p', project_name, *arguments], capture_output=True).returncode


assert proxy_connects(settings.get('VPN_BACKEND_ADDRESS', '10.250.250.251'), 8080), 'The probe reaches the backend'
assert not proxy_connects(database_ip, 5432), f'The proxy opened a TCP connection to the database at {database_ip}'
assert not proxy_connects('database', 5432), 'The proxy reached the database by name'
# The rules come from the read-only file the manager wrote, at every start.
subnet = settings.get('VPN_DATABASE_SUBNET', '10.250.250.240/29')
assert subnet in (directory / '.env').read_text(), 'The installer saves the database subnet'
hba = compose('exec', '-T', 'database', 'cat', '/etc/postgresql/pg_hba.conf').split('\n')
assert [line.split() for line in hba if line.strip() and not line.startswith('#')] == [
    ['local', 'all', 'postgres', 'trust'], ['local', 'all', 'all', 'scram-sha-256'], ['host', 'veilpost', 'veilpost', subnet, 'scram-sha-256'],
], hba
assert compose('exec', '-T', 'database', 'psql', '-At', '--no-psqlrc', '-U', 'postgres', '-c', 'SHOW hba_file').strip() == \
    '/etc/postgresql/pg_hba.conf', 'hba_file'


def tcp_login(user, database, password_path):
    """psql over TCP inside the database container; the password arrives on standard input."""
    return subprocess.run(['docker', 'compose', '--project-directory', str(directory), '--env-file', str(directory / '.env'),
                           '-f', str(directory / 'compose.yaml'), '-p', project_name, 'exec', '-T', 'database', 'sh', '-c',
                           f'read -r PGPASSWORD; export PGPASSWORD; exec psql -At --no-psqlrc -h 127.0.0.1 -U {user} -d {database} -c "SELECT 1"'],
                          input=password_path.read_text(), text=True, capture_output=True)


# The superuser is refused by the rules, not by a wrong password.
refused = tcp_login('postgres', 'postgres', superuser_file)
assert refused.returncode != 0 and 'no pg_hba.conf entry' in refused.stderr and 'password authentication failed' not in refused.stderr, \
    refused.stderr
roles = compose('exec', '-T', 'database', 'psql', '-At', '--no-psqlrc', '-U', 'postgres', '-c',
                "SELECT rolsuper,rolcreatedb,rolcreaterole,rolreplication FROM pg_roles WHERE rolname='veilpost'").strip()
assert roles == 'f|f|f|f', roles
# The backend reports a database outage and recovers when it returns.
compose('stop', 'database')
for _ in range(60):
    if request('/api/ready')[0] == 503:
        break
    time.sleep(1)
else:
    raise AssertionError('/api/ready stayed ready while the database was stopped')
compose('start', 'database')
wait_ready()
assert json.loads(request('/api/auth/session', cookie=cookie)[2])['user']['username'] == username, 'data survives a database restart'

# ---- Domain binding ---------------------------------------------------------

DOMAIN = 'console.veilpost.test'
ROOT = Path(__file__).resolve().parents[1]
ip_port = settings['VPN_ACCESS_PORT']
work = Path(tempfile.mkdtemp(prefix='veilpost-smoke-'))
https_port = int(os.environ.get('VPN_SMOKE_HTTPS_PORT') or 443)
assert 1024 <= https_port <= 65535 or https_port == 443, 'VPN_SMOKE_HTTPS_PORT must be a port from 1024 to 65535'
manager_env = {'CURL_HOME': str(work)}
if https_port != 443:
    print(f'NOTE: VPN_SMOKE_HTTPS_PORT={https_port}: the bound domain is published on 127.0.0.1:{https_port} of this disposable '
          'installation instead of port 443, so Docker publishing port 443 is NOT exercised in this run.', flush=True)
    installed = directory / 'compose.yaml'
    text = installed.read_text()
    published = 'published: ${VPN_ACCESS_PORT:?set VPN_ACCESS_PORT in .env}'
    assert text.count(published) == 1, 'Unexpected compose.yaml in the disposable installation'
    # Only while the manager passes VPN_SMOKE_PUBLISHED_PORT, that is, for bind-domain.
    installed.write_text(text.replace(published, 'published: ${VPN_SMOKE_PUBLISHED_PORT:-${VPN_ACCESS_PORT:?set VPN_ACCESS_PORT in .env}}'))
    manager_env['VPN_SMOKE_PUBLISHED_PORT'] = str(https_port)


def manager(*arguments, extra=None):
    return subprocess.run(['sh', str(directory / 'veilpost'), *arguments], text=True, capture_output=True,
                          env=os.environ | (extra or {}))


def closed(port, address='127.0.0.1'):
    with socket.socket() as probe:
        probe.settimeout(2)
        return probe.connect_ex((address, port)) != 0


def tls_context():
    """Full verification against the throwaway root, for requests to the domain."""
    return ssl.create_default_context(cafile=str(work / 'root.pem'))


def handshake(server_name):
    """A TLS handshake with the domain port sending server_name as SNI (None for none).

    The context accepts any certificate, so that only a refused handshake
    counts as a refusal, never an untrusted certificate."""
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.check_hostname = False
    context.verify_mode = ssl.CERT_NONE
    with socket.create_connection(('127.0.0.1', https_port), timeout=5) as raw:
        with context.wrap_socket(raw, server_hostname=server_name):
            return True


def presented_leaf():
    """SHA-256 of the leaf certificate the proxy presents for the domain."""
    connection = DomainConnection()
    try:
        connection.connect()
        return hashlib.sha256(connection.sock.getpeercert(binary_form=True)).hexdigest()
    finally:
        connection.close()


PEM_KEY = re.compile(rb'-----BEGIN ([A-Z ]*)PRIVATE KEY-----(.+?)-----END \1PRIVATE KEY-----', re.DOTALL)


def proxy_key_digests():
    """SHA-256 of every PEM private key in the proxy's writable paths.

    The files arrive as a tar stream on standard output and are searched in
    this process, so no key data appears in any command line. PEM bodies
    escaped inside JSON count too."""
    found = []
    stream = subprocess.run(['docker', 'compose', '--project-directory', str(directory), '--env-file', str(directory / '.env'),
                             '-f', str(directory / 'compose.yaml'), '-p', project_name, 'exec', '-T', 'proxy', 'sh', '-c',
                             'set --; for path in /data /config /tmp; do [ -e "$path" ] && set -- "$@" "$path"; done; tar -cf - "$@"'],
                            check=True, capture_output=True).stdout
    with tarfile.open(fileobj=io.BytesIO(stream), mode='r:') as archive:
        for member in archive:
            if not member.isfile():
                continue
            content = archive.extractfile(member).read().replace(b'\\n', b'\n').replace(b'\\/', b'/')
            for match in PEM_KEY.finditer(content):
                body = b''.join(match.group(2).split())
                try:
                    found.append(hashlib.sha256(base64.b64decode(body, validate=True)).hexdigest())
                except ValueError:
                    raise RuntimeError(f'Unreadable private key block in {member.name}')
    return found


class DomainConnection(http.client.HTTPSConnection):
    """HTTPS to the access IP for DOMAIN, whatever DNS says, trusting only the throwaway root."""

    def __init__(self):
        super().__init__('127.0.0.1', https_port, timeout=5, context=tls_context())

    def connect(self):
        self.sock = self._context.wrap_socket(socket.create_connection((self.host, self.port), self.timeout), server_hostname=DOMAIN)


def domain_request(path, data=None, cookie=None, host=DOMAIN, origin='https://' + DOMAIN):
    headers = {'Host': host, 'Origin': origin, 'Content-Type': 'application/json', 'X-Requested-With': 'Veilpost'}
    if cookie:
        headers['Cookie'] = cookie
    connection = DomainConnection()
    try:
        connection.request('GET' if data is None else 'POST', path, None if data is None else json.dumps(data), headers)
        response = connection.getresponse()
        return response.status, response.headers, response.read()
    finally:
        connection.close()


def wait_domain():
    for _ in range(60):
        try:
            if domain_request('/api/ready')[0] == 200:
                return
        except (OSError, ssl.SSLError):
            pass
        time.sleep(1)
    raise RuntimeError('The bound domain did not answer through the proxy.')


assert closed(https_port), f'Port {https_port} on 127.0.0.1 is in use; the domain test needs it (see VPN_SMOKE_HTTPS_PORT)'
image = json.loads(compose('config', '--format', 'json'))['services']['backend']['image']
architecture = subprocess.run(['docker', 'version', '--format', '{{.Server.Arch}}'], check=True, text=True, capture_output=True).stdout.strip()
subprocess.run(['go', 'build', '-trimpath', '-o', str(work / 'seedcert'), './tests/stack/seedcert'], cwd=ROOT / 'app/backend', check=True,
               env=os.environ | {'CGO_ENABLED': '0', 'GOOS': 'linux', 'GOARCH': architecture})

# The seeder writes only while the backend is stopped. It reads master.key
# from the backend's volume and joins the database network like the backend.
compose('stop', 'backend')
# The seeder binary is copied in; the password is mounted read-only like
# the backend's, labeled for SELinux.
seeder = subprocess.run(['docker', 'create', '--network', f'{project_name}_database', '--user', '1000:1000', '--cap-drop', 'ALL',
                         '--security-opt', 'no-new-privileges:true', '-e', 'VPN_STACK_TEST=disposable', '-e', 'VPN_DATABASE_HOST=database',
                         '-e', 'VPN_DATABASE_PASSWORD_FILE=/run/secrets/database-password', '-v', f'{project_name}_backend-data:/data',
                         '-v', f'{password_file}:/run/secrets/database-password:ro,z',
                         '--entrypoint', '/usr/local/bin/seedcert', image, '-data', '/data', '-domain', DOMAIN],
                        check=True, text=True, capture_output=True).stdout.strip()
try:
    subprocess.run(['docker', 'cp', str(work / 'seedcert'), f'{seeder}:/usr/local/bin/seedcert'], check=True, capture_output=True)
    seeded = subprocess.run(['docker', 'start', '--attach', seeder], check=True, text=True, capture_output=True).stdout
finally:
    subprocess.run(['docker', 'rm', '--force', seeder], capture_output=True)
seed = json.loads(seeded)
(work / 'root.pem').write_text(seed['root'])
# curl in the manager trusts only the throwaway root, and with the local
# override reaches the domain's port 443 on the override port.
curlrc = f"cacert = \"{work / 'root.pem'}\"\n"
if https_port != 443:
    curlrc += f'connect-to = {DOMAIN}:443:127.0.0.1:{https_port}\n'
(work / '.curlrc').write_text(curlrc)
compose('up', '-d', '--wait', '--wait-timeout', '120', 'backend')

# check-domain answers for the seeded domain only.
check = compose('exec', '-T', 'backend', '/usr/local/bin/veilpost-api', 'access', 'check-domain', '--json', DOMAIN)
assert json.loads(check) == {'domain': DOMAIN, 'covered': True, 'certificateId': seed['certificateId'], 'notAfter': json.loads(check)['notAfter']}
uncovered = subprocess.run(['docker', 'compose', '--project-directory', str(directory), '--env-file', str(directory / '.env'), '-f', str(directory / 'compose.yaml'),
                            '-p', project_name, 'exec', '-T', 'backend', '/usr/local/bin/veilpost-api', 'access', 'check-domain', '--json', 'other.veilpost.test'],
                           text=True, capture_output=True)
assert uncovered.returncode == 1 and json.loads(uncovered.stdout)['covered'] is False, 'An uncovered domain must fail the check'
refused = manager('bind-domain', 'other.veilpost.test')
assert refused.returncode != 0 and 'No valid certificate covers' in refused.stderr, refused.stderr
assert 'VPN_ACCESS_DOMAIN' not in (directory / '.env').read_text()

bound = manager('bind-domain', DOMAIN, extra=manager_env)
assert bound.returncode == 0, bound.stdout + bound.stderr
assert f'WARNING: {DOMAIN} does not resolve' in bound.stderr, 'bind-domain warns about missing DNS'
assert f'https://{DOMAIN}' in bound.stdout
env = dict(line.split('=', 1) for line in (directory / '.env').read_text().splitlines() if '=' in line and not line.startswith('#'))
assert (env['VPN_ACCESS_DOMAIN'], env['VPN_ACCESS_PORT'], env['VPN_ACCESS_IP_PORT']) == (DOMAIN, '443', ip_port), env
wait_domain()
assert presented_leaf() == seed['leafSha256'], 'The proxy presents the seeded certificate for the domain'

# Only 443 is published, on the access IP; the IP port and port 80 are closed.
container = compose('ps', '-q', 'proxy').strip()
ports = json.loads(subprocess.run(['docker', 'inspect', '--format', '{{json .NetworkSettings.Ports}}', container], check=True, text=True,
                                  capture_output=True).stdout)
published = {key: value for key, value in ports.items() if value}
assert published == {'8443/tcp': [{'HostIp': '127.0.0.1', 'HostPort': str(https_port)}]}, published
assert closed(int(ip_port)), 'Access by the IP port must be closed'
if https_port == 443:
    # With the local override, other services of the host may answer on 80;
    # the published ports above show that the stack publishes none there.
    assert closed(80), 'Domain mode has no port 80 listener'

# The session from IP access is still valid; the domain is the only origin.
status, headers, body = domain_request('/api/auth/session', cookie=cookie)
assert status == 200 and json.loads(body)['user']['username'] == username, f'session over the domain: {status}'
assert headers['Strict-Transport-Security'] == 'max-age=31536000', 'HSTS'
assert "frame-ancestors 'none'" in headers['Content-Security-Policy'] and 'Server' not in headers
assert 'Alt-Svc' not in headers, 'No HTTP/3 is advertised'
status, _, body = domain_request('/settings/security')
assert status == 200 and b'id="root"' in body, 'History fallback over the domain'
assert domain_request('/', host='127.0.0.1')[0] == 421, 'The proxy refuses the IP as Host'
assert domain_request('/api/auth/session', host='other.veilpost.test')[0] == 421, 'The proxy refuses other hosts'
assert domain_request('/api/auth/logout', {}, cookie=cookie, origin=console)[0] == 403, 'The backend refuses the IP origin'
for server_name in (None, 'other.veilpost.test'):
    try:
        handshake(server_name)
    except (ssl.SSLError, ConnectionError):
        continue
    raise AssertionError(f'A TLS handshake for {server_name!r} must fail')

# The certificate serving the domain cannot be deleted.
status, _, body = domain_request(f"/api/certificates/{seed['certificateId']}/delete", {}, cookie=cookie)
assert status == 409 and json.loads(body)['code'] == 'CERTIFICATE_IN_USE', f'delete answered {status} {body!r}'

# The private key reached Caddy only through the admin API: nothing on its
# volumes (or anywhere in its filesystem tree it may write) holds it.
digests = proxy_key_digests()
assert not set(digests) & set(seed['keyDigests']), 'The domain key was found in the proxy\'s files'
print(f'Private keys in the proxy files: {len(digests)}; none is the domain key.', flush=True)

# After a proxy restart the backend loads the certificate again.
compose('restart', 'proxy')
wait_domain()
assert presented_leaf() == seed['leafSha256'], 'The proxy presents the seeded certificate again after a restart'
assert json.loads(domain_request('/api/auth/session', cookie=cookie)[2])['user']['username'] == username
assert manager('set-port', '24000', extra=manager_env).returncode != 0, 'set-port is refused in domain mode'

# Unbinding restores the IP port without the console.
unbound = manager('unbind-domain')
assert unbound.returncode == 0, unbound.stdout + unbound.stderr
env = dict(line.split('=', 1) for line in (directory / '.env').read_text().splitlines() if '=' in line and not line.startswith('#'))
assert env['VPN_ACCESS_PORT'] == ip_port and 'VPN_ACCESS_DOMAIN' not in env and 'VPN_ACCESS_IP_PORT' not in env, env
wait_ready()
assert json.loads(request('/api/auth/session', cookie=cookie)[2])['user']['username'] == username
assert request('/api/auth/session', host=DOMAIN)[0] == 421, 'The domain is refused after unbinding'
assert closed(https_port), 'The domain port is closed after unbinding'
# With IP access back, the certificate may be deleted again.
assert request(f"/api/certificates/{seed['certificateId']}/delete", {}, cookie=cookie)[0] == 204

request('/api/auth/logout', {}, cookie=cookie)
# No log of the stack holds the database password or a connection string.
logs = compose('logs', '--no-color')
for secret in (password_file, superuser_file):
    assert secret.read_text().strip() not in logs, f'{secret.name} in the logs'
assert 'password=' not in logs and 'postgres://' not in logs, 'connection strings in the logs'
# Health probes and the backend sign in only where the rules allow, so the
# only rejected connection in the logs is this test's superuser probe.
rejected = [line for line in logs.splitlines() if 'no pg_hba.conf entry' in line]
assert rejected and all('user "postgres"' in line for line in rejected), rejected
published_on = 'HTTPS on 443 only' if https_port == 443 else f'HTTPS only, published on {https_port} instead of 443 (443 not exercised)'
print('PASS: setup link, session, proxy routing and headers, reconfiguration after a proxy restart, closed control network, '
      'database isolation, hardening, access rules, outage and restart, '
      f'domain binding ({published_on}, seeded certificate presented, HSTS, no IP access, key kept off the proxy files, certificate in use), '
      'unbinding')
