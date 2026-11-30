"""Shared, repository-scoped tool selection and subprocess execution."""
import contextlib
import os
import re
from pathlib import Path
import secrets
import shutil
import signal
import stat
import subprocess
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
FRONTEND = ROOT / 'app/frontend'
FRONTEND_DIST = ROOT / 'dist/frontend'
BACKEND = ROOT / 'app/backend'
AGENT = ROOT / 'app/agent'


def run(args, cwd=ROOT, env=None, capture=False):
    result = subprocess.run(
        [str(arg) for arg in args], cwd=cwd, env=env,
        check=True, text=True, capture_output=capture,
    )
    return result.stdout if capture else result


def go_environment():
    env = os.environ.copy()
    env.update(GOTOOLCHAIN='local', GOTELEMETRY='off')
    env.setdefault('GOCACHE', str(ROOT / '.runtime/go-build'))
    env.setdefault('GOMODCACHE', str(ROOT / '.runtime/go-mod'))
    return env


def go_binary():
    version = (BACKEND / '.go-version').read_text().strip()
    local = ROOT / f'.runtime/toolchains/go{version}/bin/go'
    binary = os.environ.get('GO') or (str(local) if local.is_file() else shutil.which('go'))
    if not binary:
        raise RuntimeError(f'Go {version} is required; install the version in app/backend/.go-version.')
    actual = run([binary, 'version'], env=go_environment(), capture=True).split()[2]
    if actual != f'go{version}':
        raise RuntimeError(f'Go {version} required, found {actual}.')
    return binary


def check_frontend_tools():
    import json
    package = json.loads((FRONTEND / 'package.json').read_text())
    expected_node = (FRONTEND / '.nvmrc').read_text().strip()
    expected_bun = package['packageManager'].split('@')[1]
    for tool, expected in [('node', expected_node), ('bun', expected_bun)]:
        binary = shutil.which(tool)
        if not binary:
            raise RuntimeError(f'{tool} {expected} is required.')
        actual = run([binary, '--version'], capture=True).strip().removeprefix('v')
        if actual != expected:
            raise RuntimeError(f'{tool} {expected} required, found {actual}; select the pinned version first.')


def frontend(*args):
    check_frontend_tools()
    return run(['bun', *args], cwd=FRONTEND)


# The PostgreSQL image of every stack and test database. compose.yaml,
# deploy/compose.yaml and app/backend/internal/devserver pin the same
# reference; scripts/tests/test_database.py checks that they agree.
DATABASE_IMAGE = ('docker.io/library/postgres:18.7-alpine3.24'
                  '@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71')
def database_hba(clients='all'):
    """The database's access rules, mounted read-only as its hba_file.

    deploy/veilpost (database_hba) and app/backend/internal/devserver
    (databaseHBA) write the same text; scripts/tests/test_database.py checks
    that they agree.
    """
    return ('# Written by Veilpost; the database loads it read-only at every start.\n'
            '# TYPE  DATABASE  USER      ADDRESS  METHOD\n'
            'local   all       postgres           trust\n'
            'local   all       all                scram-sha-256\n'
            f'host    veilpost  veilpost  {clients}  scram-sha-256\n')


def private_directory(path):
    """Create path as a 0700 directory of this user, or check an existing one.

    A symbolic link or a directory of another user is refused; a wrong mode
    is corrected.
    """
    path.parent.mkdir(parents=True, exist_ok=True)
    try:
        path.mkdir(mode=0o700)
    except FileExistsError:
        pass
    info = os.lstat(path)
    if stat.S_ISLNK(info.st_mode) or not stat.S_ISDIR(info.st_mode):
        raise RuntimeError(f'{path} must be a directory, not a link or a file.')
    if info.st_uid != os.getuid():
        raise RuntimeError(f'{path} belongs to another user.')
    if stat.S_IMODE(info.st_mode) != 0o700:
        os.chmod(path, 0o700)
    return path


def publish_once(path, content, mode):
    """Write content to path unless path exists, through a unique temporary file.

    The file appears complete or not at all, and an existing file is never
    replaced. Returns whether this call created it.
    """
    if os.path.lexists(path):
        if os.path.islink(path) or not path.is_file() or path.stat().st_size == 0:
            raise RuntimeError(f'{path} is not a regular, non-empty file; restore it or remove it.')
        return False
    descriptor, temporary = tempfile.mkstemp(prefix='.publish-', dir=path.parent)
    try:
        with os.fdopen(descriptor, 'w') as handle:
            handle.write(content)
        os.chmod(temporary, mode)
        try:
            os.link(temporary, path)
        except FileExistsError:
            return False
        return True
    finally:
        os.unlink(temporary)


def publish(path, content, mode):
    """Replace path with content atomically (for files that are not secrets)."""
    descriptor, temporary = tempfile.mkstemp(prefix='.publish-', dir=path.parent)
    try:
        with os.fdopen(descriptor, 'w') as handle:
            handle.write(content)
        os.chmod(temporary, mode)
        os.replace(temporary, path)
    except BaseException:
        if os.path.lexists(temporary):
            os.unlink(temporary)
        raise


# Environment that hands the test database to Go tests and the browser-test
# backend: an address and a password file, never a URL with a password.
TEST_DATABASE_VARIABLES = ('VPN_TEST_DATABASE_ADDR', 'VPN_TEST_DATABASE_USER', 'VPN_TEST_DATABASE_PASSWORD_FILE',
                           'VPN_TEST_DATABASE_CONTAINER')
TEST_DATABASE_USER = 'veilpost_test'


def docker_available():
    try:
        return subprocess.run(['docker', 'version', '--format', '{{.Server.Version}}'], capture_output=True,
                              timeout=30).returncode == 0
    except (OSError, subprocess.TimeoutExpired):
        return False


TEST_DATABASE_LABEL = 'veilpost.test-database'


def _docker(*arguments, timeout=60):
    return subprocess.run(['docker', *arguments], capture_output=True, text=True, timeout=timeout)


def _check_run_directory(password_file):
    """The run directory and the password file of this checkout's wrapper, owned by this user."""
    base = (ROOT / '.runtime/test-database').resolve()
    run_dir = password_file.parent
    if run_dir.parent.resolve() != base or not run_dir.name.startswith('run-'):
        raise RuntimeError(f'{password_file} is not in a run directory of {base}.')
    for path, kind, mode in ((run_dir, stat.S_ISDIR, 0o700), (password_file, stat.S_ISREG, 0o600)):
        info = os.lstat(path)
        if not kind(info.st_mode) or info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) != mode:
            raise RuntimeError(f'{path} is not a private {"directory" if kind is stat.S_ISDIR else "file"} of this user.')
    return run_dir


def verify_test_database(variables):
    """Check inherited test database variables before reusing them.

    The container must be the running one that this checkout's wrapper
    started for that run directory (by ID and labels), and the address must
    be its published port.
    """
    if variables['VPN_TEST_DATABASE_USER'] != TEST_DATABASE_USER:
        raise RuntimeError('VPN_TEST_DATABASE_USER is not the test role.')
    run_dir = _check_run_directory(Path(variables['VPN_TEST_DATABASE_PASSWORD_FILE']))
    container = variables['VPN_TEST_DATABASE_CONTAINER']
    if not re.fullmatch(r'[0-9a-f]{64}', container):
        raise RuntimeError('VPN_TEST_DATABASE_CONTAINER is not a container ID.')
    inspected = _docker('container', 'inspect', '--format',
                        '{{.Id}}|{{.State.Running}}|{{index .Config.Labels "' + TEST_DATABASE_LABEL + '"}}|'
                        '{{index .Config.Labels "' + TEST_DATABASE_LABEL + '.run"}}', container)
    if inspected.returncode != 0 or inspected.stdout.strip() != f'{container}|true|true|{run_dir}':
        raise RuntimeError('VPN_TEST_DATABASE_CONTAINER is not the running test database of this run.')
    published = _docker('port', container, '5432/tcp')
    if published.returncode != 0 or variables['VPN_TEST_DATABASE_ADDR'] not in published.stdout.split():
        raise RuntimeError('VPN_TEST_DATABASE_ADDR is not the published port of the test database.')


def _teardown(container, run_dir):
    """Remove the container by ID and verify it is gone; a second signal cannot interrupt this."""
    previous = {signum: signal.signal(signum, signal.SIG_IGN) for signum in (signal.SIGINT, signal.SIGTERM)}
    try:
        try:
            if container:
                _docker('rm', '--force', '--volumes', container, timeout=120)
                if _docker('container', 'inspect', container).returncode == 0:
                    raise RuntimeError(f'The test database container {container[:12]} could not be removed.')
        finally:
            # The password files go even when the container removal failed.
            shutil.rmtree(run_dir, ignore_errors=True)
    finally:
        for signum, handler in previous.items():
            signal.signal(signum, handler)


@contextlib.contextmanager
def test_database():
    """Start one disposable PostgreSQL container for a test run.

    Yields the environment variables that name it. The container runs as the
    current user with its data on tmpfs and publishes PostgreSQL on a random
    loopback port only; its passwords are 0600 files in a run directory
    under .runtime/test-database/. Both are removed when the block ends, also
    after an error or SIGINT/SIGTERM. Inherited variables are reused only
    when they name the running container of this checkout's run.
    """
    if any(os.environ.get(name) for name in TEST_DATABASE_VARIABLES):
        variables = {name: os.environ.get(name, '') for name in TEST_DATABASE_VARIABLES}
        if not all(variables.values()):
            raise RuntimeError('Set all VPN_TEST_DATABASE_* variables or none; scripts/test-database.py sets them.')
        verify_test_database(variables)
        yield variables
        return
    if not docker_available():
        raise RuntimeError('The tests need a disposable PostgreSQL container, but Docker is not available: '
                           'install and start Docker, and make sure this user may run `docker` (the docker group).')
    base = ROOT / '.runtime/test-database'
    base.mkdir(parents=True, exist_ok=True, mode=0o700)
    run_dir = Path(tempfile.mkdtemp(prefix='run-', dir=base))
    name = f'veilpost-test-database-{os.getpid()}-{secrets.token_hex(4)}'
    password_file = run_dir / 'password'
    superuser_file = run_dir / 'superuser-password'
    container = ''
    previous = {}

    def stop(signum, _frame):
        raise KeyboardInterrupt(f'signal {signum}')

    for signum in (signal.SIGINT, signal.SIGTERM):
        previous[signum] = signal.signal(signum, stop)
    try:
        for path in (password_file, superuser_file):
            descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(descriptor, 'w') as handle:
                handle.write(secrets.token_urlsafe(32) + '\n')
        owner = f'{os.getuid()}:{os.getgid()}'
        tmpfs = f'rw,uid={os.getuid()},gid={os.getgid()},mode=0700'
        started = subprocess.run([
            'docker', 'run', '--detach', '--name', name, '--label', f'{TEST_DATABASE_LABEL}=true',
            '--label', f'{TEST_DATABASE_LABEL}.run={run_dir}',
            '--user', owner, '--cap-drop', 'ALL', '--security-opt', 'no-new-privileges:true',
            '--tmpfs', f'/var/lib/postgresql:{tmpfs}', '--tmpfs', f'/var/run/postgresql:{tmpfs}', '--tmpfs', '/tmp',
            '--volume', f'{password_file}:/run/secrets/database-password:ro,z',
            '--volume', f'{superuser_file}:/run/secrets/database-superuser-password:ro,z',
            '--env', 'POSTGRES_USER=postgres', '--env', 'POSTGRES_PASSWORD_FILE=/run/secrets/database-superuser-password',
            '--env', 'POSTGRES_INITDB_ARGS=--auth-local=trust --auth-host=scram-sha-256',
            '--publish', '127.0.0.1::5432', DATABASE_IMAGE,
            # Test data is disposable, so durability is traded for speed.
            '-c', 'fsync=off', '-c', 'synchronous_commit=off', '-c', 'full_page_writes=off', '-c', 'max_connections=500',
            # An autovacuum worker connected to a test database makes the
            # test role's DROP DATABASE ... WITH (FORCE) fail with 42501:
            # since PostgreSQL 18 only pg_signal_autovacuum_worker may end it.
            '-c', 'autovacuum=off',
        ], check=True, capture_output=True, text=True, timeout=300)
        container = started.stdout.strip()
        if not re.fullmatch(r'[0-9a-f]{64}', container):
            raise RuntimeError('Docker did not report the test database container ID.')
        deadline = time.monotonic() + 90
        # The final server is the first one to listen on TCP.
        while _docker('exec', container, 'pg_isready', '-q', '-h', '127.0.0.1', '-U', 'postgres', timeout=30).returncode != 0:
            if time.monotonic() > deadline:
                raise RuntimeError('The test database did not become ready within 90 seconds.')
            time.sleep(.3)
        # The tests connect as a role that may create databases and nothing
        # more, like the production role, which owns its database.
        sql = ("\\set ON_ERROR_STOP on\n\\set password `head -n 1 /run/secrets/database-password`\n"
               f"CREATE ROLE {TEST_DATABASE_USER} LOGIN CREATEDB NOSUPERUSER NOCREATEROLE NOREPLICATION PASSWORD :'password';\n"
               # As deploy/database-init.sh grants the backend role: a restore
               # keeps rejected rows out of the server log.
               f"GRANT SET ON PARAMETER log_min_messages, log_min_error_statement TO {TEST_DATABASE_USER};\n")
        subprocess.run(['docker', 'exec', '-i', container, 'psql', '-q', '--no-psqlrc', '-U', 'postgres', '-d', 'postgres'],
                       input=sql, text=True, check=True, capture_output=True, timeout=60)
        port = _docker('port', container, '5432/tcp', timeout=30).stdout.split()[0].rsplit(':', 1)[1]
        yield {'VPN_TEST_DATABASE_ADDR': f'127.0.0.1:{port}', 'VPN_TEST_DATABASE_USER': TEST_DATABASE_USER,
               'VPN_TEST_DATABASE_PASSWORD_FILE': str(password_file), 'VPN_TEST_DATABASE_CONTAINER': container}
    finally:
        for signum, handler in previous.items():
            signal.signal(signum, handler)
        if not container:
            # A container may exist under its name when `docker run` was interrupted.
            found = _docker('container', 'inspect', '--format', '{{.Id}}|{{index .Config.Labels "' + TEST_DATABASE_LABEL + '.run"}}', name)
            identifier, _, label = found.stdout.strip().partition('|')
            if found.returncode == 0 and label == str(run_dir):
                container = identifier
        _teardown(container, run_dir)


def quote_identifier(name):
    """A PostgreSQL identifier for generated test database names only."""
    if not re.fullmatch(r'[a-z_][a-z0-9_]{0,62}', name):
        raise ValueError(f'Unexpected database name: {name!r}')
    return '"' + name + '"'


def test_database_psql(variables, sql, database='postgres'):
    """Run SQL as the limited test role, on the local socket of the run's test database container."""
    verify_test_database(variables)
    return subprocess.run(['docker', 'exec', '-i', variables['VPN_TEST_DATABASE_CONTAINER'], 'psql', '-q', '--no-psqlrc',
                           '-v', 'ON_ERROR_STOP=1', '-U', variables['VPN_TEST_DATABASE_USER'], '-d', database],
                          input=sql, text=True, check=True, capture_output=True, timeout=60)


def backend_make(target):
    return run(['make', '-C', BACKEND, f'GO={go_binary()}', target], env=go_environment())


def agent_make(target):
    return run(['make', '-C', AGENT, f'GO={go_binary()}', target], env=go_environment())
