"""Real authentication/persistence smoke test, restricted to an empty CI stack.

It also checks the database container: data survives backend and database
restarts, /api/ready reports the database's outage, the database publishes no
port and is unreachable from the frontend, the backend role is no superuser,
the superuser cannot sign in over TCP, and the container is hardened.
"""
import http.cookiejar
import json
import os
import secrets
import subprocess
import time
from urllib.error import HTTPError, URLError
from urllib.request import HTTPCookieProcessor, ProxyHandler, Request, build_opener
import compose
from compose import command, endpoint

if os.environ.get('CI') != 'true' or os.environ.get('VPN_COMPOSE_PROJECT') != 'veilpost-ci':
    raise SystemExit('This test only runs with CI=true and VPN_COMPOSE_PROJECT=veilpost-ci.')

base = endpoint('frontend', 3000)
client = build_opener(ProxyHandler({}), HTTPCookieProcessor(http.cookiejar.CookieJar()))


def request(path, data=None):
    body = None if data is None else json.dumps(data).encode()
    req = Request(base + path, data=body, headers={'Origin': base, 'Content-Type': 'application/json', 'X-Requested-With': 'Veilpost'})
    with client.open(req, timeout=5) as response:
        return None if response.status == 204 else json.load(response)


assert request('/api/auth/session').get('setupRequired') is True, 'Refusing to modify a non-empty authentication database'
username = 'smoke_' + secrets.token_hex(8)
password = secrets.token_urlsafe(32)
command('exec', '-T', 'backend', '/usr/local/bin/veilpost-api', 'admin-create', '--username', username, '--password-stdin', input=password + '\n')
assert request('/api/auth/login', {'username': username, 'password': password})['status'] == 'authenticated'
command('restart', 'backend')
for attempt in range(60):
    try:
        if request('/api/ready')['status'] == 'ready': break
    except (URLError, ValueError): pass
    time.sleep(.5)
else: raise RuntimeError('Backend did not recover after restart')
assert request('/api/auth/session')['user']['username'] == username


def ready():
    try:
        return request('/api/ready')['status'] == 'ready'
    except HTTPError as error:
        if error.code == 503: return False
        raise
    except (URLError, ValueError):
        return False


def wait_until(condition, message, attempts=120):
    for _ in range(attempts):
        if condition(): return
        time.sleep(.5)
    raise RuntimeError(message)


# The backend reports the database's outage and recovers without a restart.
command('stop', 'database')
wait_until(lambda: not ready(), '/api/ready stayed ready while the database was stopped')
command('start', 'database')
wait_until(ready, 'Backend did not recover after the database restart')
assert request('/api/auth/session')['user']['username'] == username, 'session lost across a database restart'


def database_sql(sql, *options):
    return command('exec', '-T', 'database', 'psql', '-At', '--no-psqlrc', *options, '-c', sql, capture=True).strip()


# The backend role owns its database and has no other privilege.
roles = database_sql("SELECT rolsuper,rolcreatedb,rolcreaterole,rolreplication,rolbypassrls FROM pg_roles WHERE rolname='veilpost'",
                     '-U', 'postgres')
assert roles == 'f|f|f|f|f', f'veilpost role privileges: {roles}'
assert database_sql("SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname='veilpost'", '-U', 'postgres') == 'veilpost'
# The superuser reaches the server only on the local socket: over TCP the
# rules refuse it before any password is checked, even the right one.
runtime = compose.runtime_directory()
superuser = subprocess.run(['docker', 'compose', '-p', os.environ['VPN_COMPOSE_PROJECT'], '-f', str(compose.ROOT / 'compose.yaml'),
                            'exec', '-T', 'database', 'sh', '-c',
                            'read -r PGPASSWORD; export PGPASSWORD; exec psql -At --no-psqlrc -h 127.0.0.1 -U postgres -d postgres -c "SELECT 1"'],
                           input=(runtime / 'database-superuser-password').read_text(), text=True, capture_output=True,
                           env=dict(os.environ, VPN_DEV_RUNTIME=str(runtime)))
assert superuser.returncode != 0 and 'no pg_hba.conf entry' in superuser.stderr, superuser.stderr
assert 'password authentication failed' not in superuser.stderr, superuser.stderr
assert database_sql('SHOW hba_file', '-U', 'postgres') == '/etc/postgresql/pg_hba.conf'
# No published port, and only the backend shares a network with it: the
# frontend is not on the database network and cannot open a TCP connection
# to it, by name or by address, while the same probe reaches the backend.
container = command('ps', '-q', 'database', capture=True).strip()
settings = json.loads(subprocess.run(['docker', 'inspect', container], check=True, text=True, capture_output=True).stdout)[0]
database_networks = settings['NetworkSettings']['Networks']
assert list(database_networks) == [f"{os.environ['VPN_COMPOSE_PROJECT']}_database"], database_networks
database_ip = next(iter(database_networks.values()))['IPAddress']
frontend = command('ps', '-q', 'frontend', capture=True).strip()
frontend_networks = json.loads(subprocess.run(['docker', 'inspect', '--format', '{{json .NetworkSettings.Networks}}', frontend],
                                              check=True, text=True, capture_output=True).stdout)
assert f"{os.environ['VPN_COMPOSE_PROJECT']}_database" not in frontend_networks, frontend_networks


def frontend_connects(host, port):
    probe = (f"const s=require('net').connect({port},'{host}');s.setTimeout(2000,()=>process.exit(1));"
             "s.on('connect',()=>process.exit(0)).on('error',()=>process.exit(1))")
    try:
        command('exec', '-T', 'frontend', 'node', '-e', probe, capture=True)
        return True
    except subprocess.CalledProcessError:
        return False


assert frontend_connects('backend', 8080), 'the probe reaches the backend'
for target in ('database', database_ip):
    assert not frontend_connects(target, 5432), f'the frontend reached the database at {target}'
host = settings['HostConfig']
assert settings['Config']['User'] == '70:70' and host['ReadonlyRootfs'] is True and host['CapDrop'] == ['ALL'], host
assert 'no-new-privileges:true' in host['SecurityOpt'], host['SecurityOpt']
assert not host.get('PortBindings'), host.get('PortBindings')
assert subprocess.run(['docker', 'port', container], check=True, text=True, capture_output=True).stdout.strip() == '', \
    'the database publishes a port'
request('/api/auth/logout', {})
assert request('/api/auth/session')['status'] == 'anonymous'
print('PASS: container login, durable session after backend and database restarts, readiness during a database '
      'outage, database isolation, role privileges and hardening, and logout')
