"""The database container as the stacks run it: real Docker, the pinned image, deploy/database-init.sh.

Each test starts its own uniquely named container and volume, with the
stacks' hardening, a superuser password and a backend password in separate
files, and the access rules mounted read-only as hba_file. Everything is
removed afterwards. These tests need Docker, like `make test`.
"""
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'scripts'))
from tooling import DATABASE_IMAGE, database_hba  # noqa: E402


def docker(*arguments, check=True, timeout=120):
    return subprocess.run(['docker', *arguments], check=check, text=True, capture_output=True, timeout=timeout)


class DatabaseContainerTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.directory = Path(temporary.name) / 'secrets'
        self.directory.mkdir(mode=0o700)
        self.superuser = secrets.token_hex(32)
        self.backend = secrets.token_hex(32)
        for name, value in (('database-superuser-password', self.superuser), ('database-password', self.backend)):
            (self.directory / name).write_text(value + '\n')
            (self.directory / name).chmod(0o644)
        (self.directory / 'pg_hba.conf').write_text(database_hba('all'))
        (self.directory / 'pg_hba.conf').chmod(0o644)
        self.name = f'veilpost-container-test-{os.getpid()}-{secrets.token_hex(4)}'
        self.addCleanup(lambda: docker('volume', 'rm', '--force', self.name, check=False))
        self.addCleanup(lambda: docker('rm', '--force', self.name, check=False))

    def start(self, extra_init=None):
        """Run the container on the test volume; extra_init is (file name, content) run before ours."""
        docker('rm', '--force', self.name, check=False)
        arguments = ['run', '--detach', '--name', self.name, '--label', 'veilpost.container-test=true',
                     '--user', '70:70', '--read-only', '--cap-drop', 'ALL', '--security-opt', 'no-new-privileges:true',
                     '--tmpfs', '/tmp', '--tmpfs', '/var/run/postgresql', '--volume', f'{self.name}:/var/lib/postgresql']
        for name, target in (('database-superuser-password', '/run/secrets/database-superuser-password'),
                             ('database-password', '/run/secrets/database-password'),
                             ('pg_hba.conf', '/etc/postgresql/pg_hba.conf')):
            arguments += ['--volume', f'{self.directory / name}:{target}:ro,z']
        arguments += ['--volume', f"{ROOT / 'deploy/database-init.sh'}:/docker-entrypoint-initdb.d/10-veilpost.sh:ro,z"]
        if extra_init:
            path = self.directory.parent / extra_init[0]
            path.write_text(extra_init[1])
            path.chmod(0o644)
            arguments += ['--volume', f'{path}:/docker-entrypoint-initdb.d/{extra_init[0]}:ro,z']
        arguments += ['--env', 'POSTGRES_USER=postgres', '--env', 'POSTGRES_PASSWORD_FILE=/run/secrets/database-superuser-password',
                      '--env', 'POSTGRES_INITDB_ARGS=--auth-local=trust --auth-host=scram-sha-256',
                      DATABASE_IMAGE, 'postgres', '-c', 'hba_file=/etc/postgresql/pg_hba.conf']
        docker(*arguments, timeout=300)

    def running(self):
        return docker('container', 'inspect', '--format', '{{.State.Running}}', self.name, check=False).stdout.strip() == 'true'

    def wait_ready(self):
        """Wait for the final server: TCP accepts connections (pg_isready over TCP needs no login)."""
        deadline = time.monotonic() + 90
        while time.monotonic() < deadline:
            if docker('exec', self.name, 'pg_isready', '-q', '-h', '127.0.0.1', check=False).returncode == 0:
                return
            if not self.running():
                self.fail('the database container stopped:\n' + self.logs())
            time.sleep(.3)
        self.fail('the database did not become ready:\n' + self.logs())

    def wait_exit(self):
        deadline = time.monotonic() + 90
        while time.monotonic() < deadline:
            if not self.running():
                return
            time.sleep(.3)
        self.fail('the database container kept running')

    def logs(self):
        result = docker('logs', self.name, check=False)
        return result.stdout + result.stderr

    def psql(self, user, database, password, sql='SELECT current_user'):
        """psql over TCP inside the container; the password reaches it on standard input of sh."""
        return subprocess.run(['docker', 'exec', '-i', self.name, 'sh', '-c',
                               f'read -r PGPASSWORD; export PGPASSWORD; exec psql -At --no-psqlrc -h 127.0.0.1 -U {user} -d {database} -c "{sql}"'],
                              input=password + '\n', text=True, capture_output=True, timeout=60)

    def test_initialization_and_rules_enforced_from_the_mounted_file(self):
        self.start()
        self.wait_ready()
        backend = self.psql('veilpost', 'veilpost', self.backend)
        self.assertEqual(backend.stdout.strip(), 'veilpost', backend.stderr)
        # The rules come from the mounted file, which the backend role cannot even name.
        self.assertIn('permission denied', self.psql('veilpost', 'veilpost', self.backend, 'SHOW hba_file').stderr)
        setting = docker('exec', self.name, 'psql', '-At', '--no-psqlrc', '-U', 'postgres', '-c', 'SHOW hba_file').stdout
        self.assertEqual(setting.strip(), '/etc/postgresql/pg_hba.conf')
        roles = docker('exec', self.name, 'psql', '-At', '--no-psqlrc', '-U', 'postgres', '-c',
                       "SELECT rolsuper,rolcreatedb,rolcreaterole,rolreplication,rolbypassrls FROM pg_roles WHERE rolname='veilpost'").stdout
        self.assertEqual(roles.strip(), 'f|f|f|f|f')
        # It may set only the two logging parameters a restore lowers.
        allowed = self.psql('veilpost', 'veilpost', self.backend, "SELECT has_parameter_privilege('log_min_messages', 'SET'),"
                            " has_parameter_privilege('log_min_error_statement', 'SET'), has_parameter_privilege('log_statement', 'SET')")
        self.assertEqual(allowed.stdout.strip(), 't|t|f', allowed.stderr)
        # The superuser is refused over TCP by the rules, with either password.
        for password in (self.superuser, self.backend):
            refused = self.psql('postgres', 'postgres', password)
            self.assertNotEqual(refused.returncode, 0)
            self.assertIn('no pg_hba.conf entry', refused.stderr)
        # The backend role reaches only its own database, and only with its password.
        self.assertIn('no pg_hba.conf entry', self.psql('veilpost', 'postgres', self.backend).stderr)
        wrong = self.psql('veilpost', 'veilpost', self.superuser)
        self.assertIn('password authentication failed', wrong.stderr)
        # Neither password appears in the container's log.
        logs = self.logs()
        self.assertNotIn(self.backend, logs)
        self.assertNotIn(self.superuser, logs)

    def test_an_interrupted_initialization_restarts_with_the_mounted_rules(self):
        # The image has already written its bootstrap rules (host all all all)
        # to the data directory when an init file runs; stop right there.
        self.start(('05-interrupt.sh', 'printf "interrupted by the test\\n" >&2\nexit 1\n'))
        self.wait_exit()
        self.assertIn('interrupted by the test', self.logs())
        # The volume now holds a database, so the next start skips the
        # initialization, but the server still loads only the mounted rules.
        self.start()
        self.wait_ready()
        self.assertIn('Skipping initialization', self.logs())
        for password in (self.superuser, self.backend):
            refused = self.psql('postgres', 'postgres', password)
            self.assertNotEqual(refused.returncode, 0)
            self.assertIn('no pg_hba.conf entry', refused.stderr)
        # The backend role was never created.
        self.assertIn('password authentication failed', self.psql('veilpost', 'veilpost', self.backend).stderr)

    def test_a_failing_initialization_logs_no_password(self):
        # An existing role makes the CREATE ROLE of database-init.sh fail.
        self.start(('05-existing-role.sql', 'CREATE ROLE veilpost;\n'))
        self.wait_exit()
        logs = self.logs()
        self.assertIn('already exists', logs)
        self.assertNotIn(self.backend, logs)
        self.assertNotIn('CREATE ROLE veilpost LOGIN', logs)


if __name__ == '__main__':
    unittest.main()
