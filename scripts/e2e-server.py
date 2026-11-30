"""Run the real Go backend and frontend against disposable test data.

The main instance (port 4173) builds the backend and serves every browser
test. `--instance setup --port 4174` serves the first-run setup tests and
`--instance restore --port 4175` the backup restore tests, each from a
database without accounts; they wait for the main instance's build and keep
their own lock, data, and session file under .runtime/e2e/<instance>/.

Each instance creates its own PostgreSQL database on the test run's server
(scripts/test-database.py, which `make test` provides) and drops it when it
stops. Started on its own, for example by `bun run test:e2e`, it runs its own
disposable server the same way.
"""
import argparse
import fcntl
import json
import os
from pathlib import Path
import secrets
import shutil
import signal
import subprocess
import tempfile
import threading
import time

from tooling import ROOT, FRONTEND, BACKEND, backend_make, check_frontend_tools, quote_identifier, test_database, test_database_psql

parser = argparse.ArgumentParser()
parser.add_argument('--instance', default='main', choices=['main', 'setup', 'restore'])
parser.add_argument('--port', type=int, default=4173)
options = parser.parse_args()

base = ROOT / '.runtime/e2e'
runtime = base if options.instance == 'main' else base / options.instance
runtime.mkdir(parents=True, exist_ok=True, mode=0o700)
stop = threading.Event()
signal.signal(signal.SIGTERM, lambda *_: stop.set())
signal.signal(signal.SIGINT, lambda *_: stop.set())


def wait_for_main_build():
    """The other instances reuse the binary the main instance has just built."""
    session = base / 'session.json'
    while not stop.wait(.2):
        try:
            pid = json.loads(session.read_text())['pid']
            os.kill(pid, 0)
            return
        except (FileNotFoundError, ValueError, KeyError, ProcessLookupError):
            continue
    raise SystemExit(0)


def database_settings(variables, name):
    """VPN_DATABASE_* of one test database: an address and a password file."""
    host, port = variables['VPN_TEST_DATABASE_ADDR'].rsplit(':', 1)
    return {'VPN_DATABASE_HOST': host, 'VPN_DATABASE_PORT': port, 'VPN_DATABASE_NAME': name,
            'VPN_DATABASE_USER': variables['VPN_TEST_DATABASE_USER'],
            'VPN_DATABASE_PASSWORD_FILE': variables['VPN_TEST_DATABASE_PASSWORD_FILE']}


def serve(variables):
    # Created, owned and dropped by the limited test role.
    name = f'veilpost_e2e_{options.instance}_{secrets.token_hex(6)}'
    test_database_psql(variables, f'CREATE DATABASE {quote_identifier(name)};\n')
    try:
        with tempfile.TemporaryDirectory(prefix='data-', dir=runtime) as temporary:
            run(Path(temporary), database_settings(variables, name), variables['VPN_TEST_DATABASE_CONTAINER'])
    finally:
        test_database_psql(variables, f'DROP DATABASE IF EXISTS {quote_identifier(name)} WITH (FORCE);\n')


def run(data, database, container):
    announcement = data / 'listen.json'
    env = dict(os.environ, VPN_ENV='development', VPN_DATA_DIR=str(data), VPN_HTTP_ADDR='127.0.0.1:0',
               VPN_ACCESS_IP='127.0.0.1', VPN_ACCESS_PORT=str(options.port), OPEN_BROWSER='false', **database)
    env.pop('VPN_PUBLIC_ORIGIN', None)
    children = []
    try:
        backend = subprocess.Popen([str(BACKEND / 'bin/veilpost-api'), '--listen-file', str(announcement)], env=env, cwd=BACKEND)
        children.append(backend)
        # The backend first waits for the database, then migrates it.
        for _ in range(1200):
            if backend.poll() is not None: raise RuntimeError('Real test backend failed to start')
            if announcement.exists(): break
            time.sleep(.05)
        info = json.loads(announcement.read_text())
        assert info['pid'] == backend.pid
        # The browser-test helpers run the real commands against the same
        # data directory and database; the file holds no password.
        (runtime / 'session.json').write_text(json.dumps({'pid': os.getpid(), 'dataDir': str(data), 'backend': info,
                                                          'database': database, 'databaseContainer': container}))
        frontend = subprocess.Popen([shutil.which('node'), 'scripts/dev.ts', '--host', '127.0.0.1', '--port', str(options.port),
                                     '--backend-host', info['ip'], '--backend-port', str(info['port']), '--no-open'],
                                    cwd=FRONTEND, env=env)
        children.append(frontend)
        while not stop.wait(.2):
            if any(child.poll() is not None for child in children): raise RuntimeError('Test service exited unexpectedly')
    finally:
        for child in reversed(children):
            if child.poll() is None:
                child.terminate()
                try: child.wait(timeout=12)
                except subprocess.TimeoutExpired: child.kill(); child.wait()
        (runtime / 'session.json').unlink(missing_ok=True)


with (runtime / 'control.lock').open('a') as lock:
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    if options.instance == 'main':
        backend_make('build')
    else:
        wait_for_main_build()
    check_frontend_tools()
    try:
        with test_database() as variables:
            # test_database() turns SIGINT and SIGTERM into KeyboardInterrupt
            # while it owns a container; outside, they end the wait loop.
            serve(variables)
    except KeyboardInterrupt:
        pass
