"""The PostgreSQL pieces of the tooling: image pins, Compose wiring, password files, the test wrapper, and the init script."""
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'scripts'))
import compose  # noqa: E402
import tooling  # noqa: E402

INIT = ROOT / 'deploy/database-init.sh'


def service(text, name, indent):
    """The block of one Compose service, by indentation."""
    match = re.search(rf'^{indent}{name}:\n((?:{indent}{indent}.*\n|\s*\n|{indent}\s+#.*\n)+)', text, re.M)
    assert match, name
    return match.group(1)


class ImageTests(unittest.TestCase):
    def test_every_copy_pins_the_same_multi_architecture_digest(self):
        self.assertRegex(tooling.DATABASE_IMAGE, r'^docker\.io/library/postgres:18\.\d+-alpine3\.\d+@sha256:[0-9a-f]{64}$')
        devserver = (ROOT / 'app/backend/internal/devserver/database_linux.go').read_text()
        self.assertIn(f'const DatabaseImage = "{tooling.DATABASE_IMAGE}"', devserver)
        for path in ('compose.yaml', 'deploy/compose.yaml'):
            text = (ROOT / path).read_text()
            self.assertEqual(re.findall(r'image: (docker\.io/library/postgres\S*)', text), [tooling.DATABASE_IMAGE], path)


class ComposeTests(unittest.TestCase):
    def check(self, path, indent):
        text = (ROOT / path).read_text()
        database = service(text, 'database', indent)
        backend = service(text, 'backend', indent)
        for setting in ("user: '70:70'", 'read_only: true', 'cap_drop: [ALL]', "no-new-privileges:true",
                        'POSTGRES_PASSWORD_FILE: /run/secrets/database-superuser-password',
                        'target: /docker-entrypoint-initdb.d/10-veilpost.sh', 'target: /etc/postgresql/pg_hba.conf',
                        "command: ['postgres', '-c', 'hba_file=/etc/postgresql/pg_hba.conf']"):
            self.assertIn(setting, database, path)
        self.assertNotIn('ports:', database, path)
        self.assertRegex(database, r'networks: \[database\]', path)
        # Four SELinux-labeled read-only bind mounts: two passwords, the
        # access rules and the init script; the backend reuses one of them.
        self.assertEqual(len(re.findall(r'^\s+selinux: z$', text, re.M)), 4, path)
        self.assertNotIn('create_host_path', text, path)
        self.assertNotRegex(text, r'(?m)^\s*secrets:', path)
        self.assertIn('*database-password', backend, path)
        self.assertNotIn('superuser', backend, path)
        self.assertIn('VPN_DATABASE_PASSWORD_FILE: /run/secrets/database-password', backend, path)
        self.assertIn('condition: service_healthy', backend, path)
        network = re.search(rf'^{indent}database:\n((?:{indent}{indent}.*\n)+)', text[text.index('\nnetworks:'):], re.M).group(1)
        self.assertIn('internal: true', network, path)
        self.assertIn("com.docker.network.bridge.inhibit_ipv4: 'true'", network, path)
        return text, database, network

    def test_development_stack(self):
        text, database, network = self.check('compose.yaml', '  ')
        for name in ('database-superuser-password', 'database-password', 'pg_hba.conf'):
            self.assertIn(f'source: ${{VPN_DEV_RUNTIME:-./.runtime/compose/veilpost-dev}}/{name}', text)
        self.assertNotIn('dev-database', text)
        self.assertNotIn('subnet', network)
        # The old volume stays mounted for master.key only.
        self.assertIn('- auth-data:/data', service(text, 'backend', '  '))
        self.assertIn('database-data:', text)

    def test_production_stack(self):
        text, database, network = self.check('deploy/compose.yaml', '    ')
        for source in ('./secrets/database-superuser-password', './secrets/database-password', './database-hba.conf'):
            self.assertIn(f'source: {source}', text)
        self.assertIn('subnet: ${VPN_DATABASE_SUBNET:-10.250.250.240/29}', network)
        proxy = service(text, 'proxy', '    ')
        self.assertNotIn('database', proxy)


class RulesTests(unittest.TestCase):
    """The three writers of the database's access rules agree."""

    def test_manager_and_tooling_agree(self):
        for clients in ('all', '10.250.250.240/29'):
            result = subprocess.run(['/bin/sh', '-c', '. "$0"; database_hba "$1"', str(ROOT / 'deploy/veilpost'), clients],
                                    env={'PATH': '/usr/bin:/bin', 'VEILPOST_LIB': '1'}, capture_output=True, text=True)
            self.assertEqual(result.stdout, tooling.database_hba(clients), result.stderr)

    def test_native_mode_agrees(self):
        source = (ROOT / 'app/backend/internal/devserver/database_linux.go').read_text()
        body = source[source.index('func databaseHBA(clients string) string {'):]
        body = body[:body.index('\n}\n')]
        lines = tooling.database_hba('CLIENTS').splitlines()
        self.assertEqual(body.count('\\n"'), len(lines))
        for line in lines:
            if 'CLIENTS' in line:
                prefix, suffix = line.split('CLIENTS')
                self.assertIn(f'"{prefix}" + clients + "{suffix}\\n"', body)
            else:
                self.assertIn(f'"{line}\\n"', body)

    def test_rules(self):
        rules = [line.split() for line in tooling.database_hba('10.0.0.0/29').splitlines() if not line.startswith('#')]
        self.assertEqual(rules, [['local', 'all', 'postgres', 'trust'], ['local', 'all', 'all', 'scram-sha-256'],
                                 ['host', 'veilpost', 'veilpost', '10.0.0.0/29', 'scram-sha-256']])


class DevelopmentFileTests(unittest.TestCase):
    def test_files_are_written_once_per_project(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary) / 'compose/veilpost-ci'
            compose.database_files(directory)
            self.assertEqual(stat.S_IMODE(directory.stat().st_mode), 0o700)
            first = {}
            for name in ('database-superuser-password', 'database-password'):
                path = directory / name
                self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o644)
                self.assertRegex(path.read_text(), r'^[A-Za-z0-9_-]{43}\n$')
                first[name] = path.read_text()
            self.assertNotEqual(first['database-password'], first['database-superuser-password'])
            self.assertEqual((directory / 'pg_hba.conf').read_text(), tooling.database_hba('all'))
            compose.database_files(directory)
            for name, value in first.items():
                self.assertEqual((directory / name).read_text(), value)
            self.assertEqual(sorted(path.name for path in directory.iterdir()),
                             ['database-password', 'database-superuser-password', 'pg_hba.conf'])

    def test_the_directory_follows_the_compose_project(self):
        with mock.patch.dict(os.environ, {'VPN_COMPOSE_PROJECT': 'veilpost-ci'}):
            self.assertEqual(compose.runtime_directory(), ROOT / '.runtime/compose/veilpost-ci')
        with mock.patch.dict(os.environ, {'VPN_COMPOSE_PROJECT': '../escape'}):
            with self.assertRaises(ValueError):
                compose.runtime_directory()

    def test_unsafe_directories_are_refused(self):
        with tempfile.TemporaryDirectory() as temporary:
            target = Path(temporary) / 'elsewhere'
            target.mkdir()
            link = Path(temporary) / 'link'
            link.symlink_to(target)
            with self.assertRaisesRegex(RuntimeError, 'not a link'):
                compose.database_files(link)
            loose = Path(temporary) / 'loose'
            loose.mkdir(mode=0o755)
            loose.chmod(0o755)
            compose.database_files(loose)
            self.assertEqual(stat.S_IMODE(loose.stat().st_mode), 0o700)


class WrapperTests(unittest.TestCase):
    CONTAINER = 'a' * 64

    def run_directory(self):
        base = ROOT / '.runtime/test-database'
        base.mkdir(parents=True, exist_ok=True, mode=0o700)
        run_dir = Path(tempfile.mkdtemp(prefix='run-', dir=base))
        self.addCleanup(shutil.rmtree, run_dir, True)
        password = run_dir / 'password'
        password.write_text('test\n')
        password.chmod(0o600)
        return run_dir

    def variables(self, run_dir):
        return {'VPN_TEST_DATABASE_ADDR': '127.0.0.1:45678', 'VPN_TEST_DATABASE_USER': tooling.TEST_DATABASE_USER,
                'VPN_TEST_DATABASE_PASSWORD_FILE': str(run_dir / 'password'), 'VPN_TEST_DATABASE_CONTAINER': self.CONTAINER}

    def fake_docker(self, run_dir, running='true', port='127.0.0.1:45678'):
        def docker(*arguments, timeout=60):
            if arguments[:2] == ('container', 'inspect'):
                out = f'{self.CONTAINER}|{running}|true|{run_dir}\n'
            elif arguments[0] == 'port':
                out = port + '\n'
            else:
                out = ''
            return subprocess.CompletedProcess(arguments, 0, out, '')
        return docker

    def test_an_enclosing_run_is_reused_after_verification(self):
        run_dir = self.run_directory()
        variables = self.variables(run_dir)
        with mock.patch.dict(os.environ, variables), mock.patch.object(tooling, '_docker', self.fake_docker(run_dir)), \
                mock.patch.object(tooling, 'docker_available') as available:
            with tooling.test_database() as given:
                self.assertEqual(given, variables)
            available.assert_not_called()

    def test_inherited_variables_that_do_not_match_are_refused(self):
        run_dir = self.run_directory()
        cases = [
            ({}, self.fake_docker(run_dir, running='false'), 'not the running test database'),
            ({}, self.fake_docker(run_dir, port='127.0.0.1:1'), 'not the published port'),
            ({'VPN_TEST_DATABASE_CONTAINER': 'veilpost-dev-database-1'}, self.fake_docker(run_dir), 'not a container ID'),
            ({'VPN_TEST_DATABASE_USER': 'postgres'}, self.fake_docker(run_dir), 'not the test role'),
            ({'VPN_TEST_DATABASE_PASSWORD_FILE': '/etc/passwd'}, self.fake_docker(run_dir), 'not in a run directory'),
            ({'VPN_TEST_DATABASE_ADDR': ''}, self.fake_docker(run_dir), 'all VPN_TEST_DATABASE_'),
        ]
        for change, docker, message in cases:
            with mock.patch.dict(os.environ, self.variables(run_dir) | change), mock.patch.object(tooling, '_docker', docker):
                with self.assertRaisesRegex(RuntimeError, message):
                    with tooling.test_database():
                        pass
        (run_dir / 'password').chmod(0o644)
        with mock.patch.dict(os.environ, self.variables(run_dir)), mock.patch.object(tooling, '_docker', self.fake_docker(run_dir)):
            with self.assertRaisesRegex(RuntimeError, 'not a private file'):
                with tooling.test_database():
                    pass

    def test_teardown_verifies_the_removal_and_always_removes_the_passwords(self):
        run_dir = self.run_directory()
        calls = []

        def docker(*arguments, timeout=60):
            calls.append(arguments)
            # The container is still there after `docker rm`.
            return subprocess.CompletedProcess(arguments, 0, '', '')
        with mock.patch.object(tooling, '_docker', docker):
            with self.assertRaisesRegex(RuntimeError, 'could not be removed'):
                tooling._teardown(self.CONTAINER, run_dir)
        self.assertEqual(calls[0], ('rm', '--force', '--volumes', self.CONTAINER))
        self.assertFalse(run_dir.exists())

    def test_missing_docker_is_reported(self):
        cleared = {name: '' for name in tooling.TEST_DATABASE_VARIABLES}
        with mock.patch.dict(os.environ, cleared), mock.patch.object(tooling, 'docker_available', return_value=False):
            with self.assertRaisesRegex(RuntimeError, 'Docker is not available'):
                with tooling.test_database():
                    pass

    def test_identifiers(self):
        self.assertEqual(tooling.quote_identifier('veilpost_e2e_main_0a1b'), '"veilpost_e2e_main_0a1b"')
        for name in ('', 'Upper', 'a"b', 'a b', 'x' * 64, '1abc'):
            with self.assertRaises(ValueError):
                tooling.quote_identifier(name)

    def test_usage(self):
        result = subprocess.run([sys.executable, str(ROOT / 'scripts/test-database.py')], capture_output=True, text=True)
        self.assertEqual(result.returncode, 2)
        self.assertIn('test-database.py -- COMMAND', result.stderr)


class InitScriptTests(unittest.TestCase):
    """database-init.sh with a fake psql; the container tests run the real one."""

    def run_init(self, password='backend-password-from-its-file'):
        shell = shutil.which('bash') or '/bin/sh'
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            (root / 'bin').mkdir()
            psql = root / 'bin/psql'
            psql.write_text('#!/bin/sh\nprintf "%s\\n" "$*" > "$STATE/args"\ncat > "$STATE/sql"\n')
            psql.chmod(0o755)
            script = INIT.read_text().replace('/run/secrets/database-password', str(root / 'database-password'))
            (root / 'init.sh').write_text(script)
            if password is not None:
                (root / 'database-password').write_text(password + '\n')
            env = {'PATH': f"{root / 'bin'}:/usr/bin:/bin", 'STATE': str(root), 'POSTGRES_PASSWORD': 'the-superuser-password'}
            result = subprocess.run([shell, '-c', '. "$0" && echo sourced', str(root / 'init.sh')], env=env, capture_output=True, text=True)
            sql = (root / 'sql').read_text() if (root / 'sql').exists() else ''
            args = (root / 'args').read_text() if (root / 'args').exists() else ''
            return result, sql, args

    def test_role_from_its_own_password_file_without_logging(self):
        result, sql, args = self.run_init()
        self.assertIn('sourced', result.stdout, result.stderr)
        statements = sql.splitlines()
        create = next(index for index, line in enumerate(statements) if line.startswith('CREATE ROLE veilpost LOGIN NOSUPERUSER'))
        for setting in ("SET log_statement = 'none';", "SET log_min_error_statement = 'panic';", '\\set VERBOSITY terse'):
            self.assertLess(statements.index(setting), create, setting)
        self.assertIn('\\set veilpost_password `head -n 1 ', sql)
        self.assertIn("PASSWORD :'veilpost_password'", sql)
        self.assertIn('CREATE DATABASE veilpost OWNER veilpost', sql)
        # Neither password is on psql's command line or in the SQL text.
        for secret in ('backend-password-from-its-file', 'the-superuser-password'):
            self.assertNotIn(secret, sql + args)
        self.assertNotIn('POSTGRES_PASSWORD', sql)
        self.assertNotIn('pg_hba', sql)

    def test_a_missing_password_file_stops_the_initialization(self):
        result, sql, _ = self.run_init(password=None)
        self.assertNotIn('sourced', result.stdout)
        self.assertIn('missing or empty', result.stderr)
        self.assertEqual(sql, '')


if __name__ == '__main__':
    unittest.main()
