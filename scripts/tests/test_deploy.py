"""The production installer and manager scripts, run with /bin/sh and fake Docker and curl.

Nothing here needs root, Docker, or the network: PATH holds only basic tools
and fakes, so the scripts are also shown to work without Python.
"""
from datetime import datetime, timezone
import os
from pathlib import Path
import shutil
import socket
import stat
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
MANAGER = ROOT / 'deploy/veilpost'
INSTALLER = ROOT / 'deploy/install.sh'
TOOLS = ('awk', 'sed', 'grep', 'od', 'tr', 'mktemp', 'chmod', 'mv', 'cp', 'rm', 'mkdir', 'cat', 'tail',
         'sleep', 'date', 'openssl', 'tar', 'env', 'stty', 'printf', 'pwd', 'sort', 'ls', 'ln')

FAKE_DOCKER = r'''#!/bin/sh
printf '%s\n' "$*" >> "$STATE/docker"
case "$*" in
info) exit 0 ;;
'compose version') echo 'Docker Compose version v5'; exit 0 ;;
*' exec -T backend /usr/local/bin/veilpost-api access check-domain --json '*)
    cat "$STATE/check" 2>/dev/null
    exit "${CHECK_RESULT:-0}"
    ;;
*' exec -T backend /usr/local/bin/veilpost-api setup-token --json')
    n=$(cat "$STATE/tokens" 2>/dev/null || echo 0)
    n=$((n + 1))
    echo "$n" > "$STATE/tokens"
    sed -n "${n}p" "$STATE/events"
    ;;
*' up -d '*) exit "${UP_RESULT:-0}" ;;
'volume inspect '*) exit "${VOLUME_RESULT:-1}" ;;
*' exec -T backend '*)
    cat > "$STATE/stdin"
    echo 'Account created.'
    exit "${BACKEND_RESULT:-0}"
    ;;
esac
exit 0
'''

FAKE_CURL = r'''#!/bin/sh
for url; do :; done
printf '%s\n' "$*" >> "$STATE/curl"
case "$url" in
*/api/ready) echo '{"status":"ready"}' ;;
*/api/auth/session)
    n=$(cat "$STATE/sessions" 2>/dev/null || echo 0)
    n=$((n + 1))
    echo "$n" > "$STATE/sessions"
    if [ "$n" -lt "${SETUP_AFTER:-3}" ]; then echo '{"status":"anonymous","setupRequired":true}'
    else echo '{"status":"anonymous","setupRequired":false}'; fi
    ;;
*) exit 22 ;;
esac
'''


FAKE_GETENT = r'''#!/bin/sh
printf '%s\n' "$*" >> "$STATE/getent"
[ -f "$STATE/hosts" ] || exit 2
cat "$STATE/hosts"
'''


class ScriptTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.bin = self.root / 'bin'
        self.state = self.root / 'state'
        self.bin.mkdir()
        self.state.mkdir()
        for tool in TOOLS:
            found = shutil.which(tool)
            if found:
                (self.bin / tool).symlink_to(found)
        for name, body in (('docker', FAKE_DOCKER), ('curl', FAKE_CURL), ('getent', FAKE_GETENT)):
            path = self.bin / name
            path.write_text(body)
            path.chmod(0o755)
        self.env = {'PATH': str(self.bin), 'STATE': str(self.state), 'LC_ALL': 'C'}

    def library(self, snippet, *args, script=MANAGER, **extra):
        """Run snippet after loading a script's functions."""
        return subprocess.run(['/bin/sh', '-c', f'. "$0"; {snippet}', str(script), *args],
                              env=self.env | {'VEILPOST_LIB': '1'} | extra, capture_output=True, text=True, input='')

    def ok(self, snippet, *args, **extra):
        result = self.library(snippet, *args, **extra)
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout

    def trace(self, name):
        path = self.state / name
        return path.read_text().splitlines() if path.exists() else []

    def installation(self, ip='127.0.0.1', port='23456', extra=''):
        """An installed manager with its settings, as install.sh leaves it."""
        directory = self.root / 'veilpost'
        directory.mkdir()
        shutil.copy(MANAGER, directory / 'veilpost')
        shutil.copy(ROOT / 'deploy/compose.yaml', directory / 'compose.yaml')
        (directory / '.env').write_text(f'COMPOSE_PROJECT_NAME=veilpost-test\nVPN_ACCESS_IP={ip}\nVPN_ACCESS_PORT={port}\n{extra}')
        (directory / '.env').chmod(0o600)
        return directory

    def manage(self, directory, *args, input='', **extra):
        return subprocess.run(['/bin/sh', str(directory / 'veilpost'), *args], env=self.env | extra,
                              capture_output=True, text=True, input=input)


class AccessTests(ScriptTest):
    def test_ipv4_addresses(self):
        for value in ('127.0.0.1', '10.0.0.1', '192.0.2.10', '223.255.255.254', '1.0.0.0'):
            self.assertEqual(self.library('valid_ipv4 "$1"', value).returncode, 0, value)
        for value in ('', '0.0.0.0', '0.1.2.3', '224.0.0.1', '255.255.255.255', '1.2.3', '1.2.3.4.', '.1.2.3.4',
                      '1..2.3', '01.2.3.4', '1.2.3.256', '1.2.3.1000', '::1', 'console.example', '1.2.3.4 ', '1.2.3.-4'):
            self.assertNotEqual(self.library('valid_ipv4 "$1"', value).returncode, 0, value)

    def test_only_addresses_of_this_host(self):
        trie = self.root / 'fib_trie'
        trie.write_text('Main:\n  +-- 0.0.0.0/0 3 0 5\n     |-- 192.0.2.10\n        /32 host LOCAL\n'
                        '     |-- 192.0.2.255\n        /32 link BROADCAST\n')
        self.assertEqual(self.ok('check_ip "$1"', '192.0.2.10', fib_trie=str(trie)), '192.0.2.10\n')
        self.assertEqual(self.ok('check_ip "$1"', '127.0.0.2', fib_trie=str(trie)), '127.0.0.2\n')
        for value in ('192.0.2.255', '198.51.100.1'):
            result = self.library('check_ip "$1"', value, fib_trie=str(trie))
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('not an address of this host', result.stderr)
        self.assertIn('Not a usable IPv4 address', self.library('check_ip "$1"', '0.0.0.0').stderr)

    def test_ports_and_listeners(self):
        for value in ('1', '443', '65535'):
            self.assertEqual(self.library('valid_port "$1"', value).returncode, 0, value)
        for value in ('', '0', '03000', '65536', '100000', 'http', '-1'):
            self.assertNotEqual(self.library('valid_port "$1"', value).returncode, 0, value)
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            listener.listen()
            port = str(listener.getsockname()[1])
            self.assertEqual(self.library('port_listening "$1"', port).returncode, 0)
            result = self.library('check_port "$1"', port)
            self.assertIn('already in use', result.stderr)
            # The stack's own current port is not a conflict.
            self.assertEqual(self.ok('check_port "$1" "$1"', port), port + '\n')
        table = self.root / 'tcp'
        table.write_text('  sl  local_address rem_address   st\n   0: 0100007F:5BA0 00000000:0000 0A\n'
                         '   1: 0100007F:5BA1 0100007F:9C40 01\n')
        self.assertEqual(self.library('port_listening 23456', tcp_tables=str(table)).returncode, 0)
        self.assertNotEqual(self.library('port_listening 23457', tcp_tables=str(table)).returncode, 0)

    def test_random_ports_avoid_the_ephemeral_range(self):
        for _ in range(20):
            port = int(self.ok('random_port'))
            self.assertTrue(10000 <= port <= 32767, port)

    def test_console_url(self):
        for ip, port, url in (('127.0.0.1', '23456', 'http://127.0.0.1:23456'), ('127.0.0.1', '80', 'http://127.0.0.1'),
                              ('192.0.2.10', '8443', 'https://192.0.2.10:8443'), ('192.0.2.10', '443', 'https://192.0.2.10')):
            self.assertEqual(self.ok('console_url "$1" "$2"', ip, port), url + '\n')


class SettingsTests(ScriptTest):
    def test_settings_file_is_private_and_rewritten_in_place(self):
        directory = self.root / 'install'
        directory.mkdir()
        self.ok('dir=$1; env_file=$1/.env; write_env veilpost 127.0.0.1 23456 10.250.250.240/29; env_set VPN_ACCESS_PORT 24000',
                str(directory))
        env = directory / '.env'
        self.assertEqual(stat.S_IMODE(env.stat().st_mode), 0o600)
        lines = env.read_text().splitlines()
        self.assertIn('COMPOSE_PROJECT_NAME=veilpost', lines)
        self.assertIn('VPN_ACCESS_IP=127.0.0.1', lines)
        self.assertEqual([line for line in lines if line.startswith('VPN_ACCESS_PORT=')], ['VPN_ACCESS_PORT=24000'])
        self.assertEqual(self.ok('env_file=$1/.env; env_get VPN_ACCESS_PORT', str(directory)), '24000\n')
        self.assertEqual(list(directory.glob('.env.*')), [])

    def test_settings_rewrite_failures_keep_the_file(self):
        directory = self.root / 'install'
        directory.mkdir()
        env = directory / '.env'
        env.write_text('VPN_ACCESS_PORT=1\n')
        env.chmod(0o600)
        # A file that holds only the replaced key is not an error (grep exits 1).
        self.ok('dir=$1; env_file=$1/.env; env_update VPN_ACCESS_PORT 2 VPN_ACCESS_DOMAIN ""', str(directory))
        self.assertEqual(env.read_text(), 'VPN_ACCESS_PORT=2\n')
        # An unreadable file is (grep exits 2): nothing changes, nothing is left behind.
        env.chmod(0)
        self.addCleanup(env.chmod, 0o600)
        for snippet in ('env_update VPN_ACCESS_PORT 3 VPN_ACCESS_DOMAIN console.example.com', 'env_set VPN_ACCESS_PORT 3'):
            result = self.library(f'dir=$1; env_file=$1/.env; {snippet}', str(directory))
            self.assertNotEqual(result.returncode, 0, snippet)
            self.assertIn('left unchanged', result.stderr)
            self.assertEqual(sorted(path.name for path in directory.iterdir()), ['.env'])
        env.chmod(0o600)
        self.assertEqual(env.read_text(), 'VPN_ACCESS_PORT=2\n')

    def test_invalid_settings_are_refused(self):
        directory = self.installation()
        (directory / '.env').write_text('COMPOSE_PROJECT_NAME=Bad Name\nVPN_ACCESS_IP=127.0.0.1\nVPN_ACCESS_PORT=1\n')
        result = self.manage(directory, 'status')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('COMPOSE_PROJECT_NAME', result.stderr)
        self.assertEqual(self.trace('docker'), [])

    def test_expiry_times(self):
        for text in ('2026-11-29T12:15:00Z', '2024-02-29T23:59:59.123456789Z', '2000-03-01T00:00:00Z', '1970-01-01T00:00:00Z'):
            expected = int(datetime.fromisoformat(text.split('.')[0].replace('Z', '')).replace(tzinfo=timezone.utc).timestamp())
            self.assertEqual(self.ok('rfc3339_epoch "$1"', text), f'{expected}\n', text)
        self.assertEqual(self.ok('clock_of "$1"', '2026-11-29T12:15:00.5Z'), '12:15:00 UTC\n')
        self.assertNotEqual(self.library('rfc3339_epoch "$1"', 'soon').returncode, 0)


class ManagerTests(ScriptTest):
    def events(self, *lines):
        (self.state / 'events').write_text(''.join(line + '\n' for line in lines))

    def token(self, value, expires):
        return f'{{"event":"token","token":"{value}","expiresAt":"{expires}","url":"http://127.0.0.1:23456/setup#token={value}"}}'

    def test_setup_links_are_renewed_until_the_administrator_exists(self):
        directory = self.installation()
        self.events(self.token('first-fixture', '2000-01-01T00:00:00Z'), self.token('second-fixture', '2099-01-01T00:00:00Z'))
        result = self.manage(directory, 'setup-token', setup_poll='0')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('setup#token=first-fixture', result.stdout)
        self.assertIn('The previous link expired. New link', result.stdout)
        self.assertIn('setup#token=second-fixture', result.stdout)
        self.assertIn('Sign in at http://127.0.0.1:23456/login', result.stdout)
        commands = self.trace('docker')
        issued = [line for line in commands if 'setup-token' in line]
        self.assertEqual(len(issued), 2)
        # Each link comes from a short run; --wait inside exec would outlive Ctrl+C.
        self.assertTrue(all(line.endswith('exec -T backend /usr/local/bin/veilpost-api setup-token --json') for line in issued))
        self.assertTrue(all('-p veilpost-test' in line and '--env-file' in line for line in issued))
        self.assertFalse(any('--wait' in line for line in issued))

    def test_setup_token_when_an_administrator_exists(self):
        directory = self.installation()
        self.events('{"event":"complete"}')
        result = self.manage(directory, 'setup-token')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('already exists', result.stdout)

    def test_setup_token_output_is_checked(self):
        directory = self.installation()
        self.events('{"event":"token","token":"x","expiresAt":"2099-01-01T00:00:00Z","url":"https://attacker.example/setup#token=x"}')
        result = self.manage(directory, 'setup-token')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('Unexpected setup-token output', result.stderr)

    def test_passwords_travel_only_on_standard_input(self):
        directory = self.installation()
        secret = 'correct horse battery staple fixture'
        result = self.manage(directory, 'admin-create', 'admin', input=secret + '\n')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.state / 'stdin').read_text(), secret + '\n')
        command, = [line for line in self.trace('docker') if 'admin-create' in line]
        self.assertTrue(command.endswith('exec -T backend /usr/local/bin/veilpost-api admin-create --username admin --password-stdin'))
        self.assertNotIn(secret, '\n'.join(self.trace('docker')))
        result = self.manage(directory, 'admin-reset-password', 'admin', input=secret + '\n')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('admin-reset-password --username admin --password-stdin', self.trace('docker')[-1])

    def test_administrator_command_failures_and_usernames(self):
        directory = self.installation()
        result = self.manage(directory, 'admin-create', 'admin', input='fixture-password-1\n', BACKEND_RESULT='1')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('did not complete', result.stderr)
        for username in ('ab', '-admin', 'admin;id', 'a' * 65):
            result = self.manage(directory, 'admin-reset-two-factor', username)
            self.assertNotEqual(result.returncode, 0, username)
        self.assertFalse(any('admin-reset-two-factor' in line for line in self.trace('docker')))
        result = self.manage(directory, 'admin-reset-two-factor', 'admin')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(self.trace('docker')[-1].endswith('admin-reset-two-factor --username admin'))
        result = self.manage(directory, 'admin-create', 'admin', input='')
        self.assertIn('standard input', result.stderr)

    def test_set_port_rewrites_settings_and_recreates_the_stack(self):
        directory = self.installation()
        result = self.manage(directory, 'set-port', '24001')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('VPN_ACCESS_PORT=24001', (directory / '.env').read_text())
        self.assertEqual(stat.S_IMODE((directory / '.env').stat().st_mode), 0o600)
        self.assertTrue(any(line.endswith('up -d --wait --wait-timeout 180') for line in self.trace('docker')))
        self.assertIn('http://127.0.0.1:24001', result.stdout)
        result = self.manage(directory, 'set-port', 'random')
        self.assertEqual(result.returncode, 0, result.stderr)
        port = int([line for line in (directory / '.env').read_text().splitlines() if line.startswith('VPN_ACCESS_PORT=')][0].split('=')[1])
        self.assertTrue(10000 <= port <= 32767)

    def test_invalid_access_changes_leave_the_settings_alone(self):
        directory = self.installation()
        before = (directory / '.env').read_text()
        for args in (('set-ip', '0.0.0.0'), ('set-ip', '198.51.100.1'), ('set-port', '0'), ('set-port', 'http'), ('set-ip',)):
            result = self.manage(directory, *args, fib_trie=str(self.root / 'missing'))
            self.assertNotEqual(result.returncode, 0, args)
        self.assertEqual((directory / '.env').read_text(), before)
        self.assertFalse(any(' up ' in line for line in self.trace('docker')))

    def test_settings_come_only_from_the_installation(self):
        directory = self.installation()
        result = self.manage(directory, 'status', VPN_ACCESS_PORT='1', COMPOSE_PROJECT_NAME='other')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('Console: http://127.0.0.1:23456 (ready)', result.stdout)
        self.assertTrue(all('-p veilpost-test' in line for line in self.trace('docker') if 'compose' in line))

    def test_loopback_has_no_internal_ca(self):
        directory = self.installation()
        result = self.manage(directory, 'ca-fingerprint')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('plain HTTP', result.stdout)

    def test_upgrade_needs_a_version(self):
        directory = self.installation()
        for version in ('', 'latest', 'v1', '../v1.2.3', 'v1.2.3;id'):
            result = self.manage(directory, 'upgrade', version)
            self.assertNotEqual(result.returncode, 0, version)
        self.assertEqual(self.trace('curl'), [])

    def test_unknown_command(self):
        result = self.manage(self.installation(), 'serve-everywhere', 'console.example')
        self.assertEqual(result.returncode, 2)
        self.assertIn('Usage: veilpost', result.stderr)


class DomainTests(ScriptTest):
    BOUND = 'VPN_ACCESS_DOMAIN=console.example.com\nVPN_ACCESS_IP_PORT=23456\n'

    def covered(self, domain='console.example.com', covered=True):
        (self.state / 'check').write_text(
            f'{{"domain":"{domain}","covered":{"true" if covered else "false"},"certificateId":"AAAAAAAAAAAAAAAAAAAAAA","notAfter":"2027-03-01T00:00:00Z"}}\n')

    def settings(self, directory):
        return dict(line.split('=', 1) for line in (directory / '.env').read_text().splitlines() if '=' in line and not line.startswith('#'))

    def test_domain_names(self):
        for value in ('console.example.com', 'a.b', 'xn--xcrx5b1z3a.example', 'a-1.example', 'x' * 63 + '.example'):
            self.assertEqual(self.library('valid_domain "$1"', value).returncode, 0, value)
        for value in ('', 'localhost', 'Console.example.com', '*.example.com', 'console.example.com.', '.example.com',
                      'a..b', '-a.example', 'a-.example', 'a.-b.example', '192.0.2.10', 'a.123', 'x' * 64 + '.example',
                      'console.example.com:443', 'a b.example', 'a_b.example', "a'b.example", 'a.b/c'):
            self.assertNotEqual(self.library('valid_domain "$1"', value).returncode, 0, value)

    def test_bind_domain_switches_to_port_443_and_keeps_the_ip_port(self):
        directory = self.installation()
        self.covered()
        (self.state / 'hosts').write_text('127.0.0.1       STREAM console.example.com\n')
        result = self.manage(directory, 'bind-domain', 'Console.Example.com', tcp_tables=str(self.root / 'none'))
        self.assertEqual(result.returncode, 0, result.stderr)
        settings = self.settings(directory)
        self.assertEqual((settings['VPN_ACCESS_DOMAIN'], settings['VPN_ACCESS_PORT'], settings['VPN_ACCESS_IP_PORT'], settings['VPN_ACCESS_IP']),
                         ('console.example.com', '443', '23456', '127.0.0.1'))
        self.assertEqual(stat.S_IMODE((directory / '.env').stat().st_mode), 0o600)
        self.assertEqual(list(directory.glob('.env.*')), [])
        commands = self.trace('docker')
        check, = [line for line in commands if 'check-domain' in line]
        # The name goes to the backend as typed; the backend returns the canonical one.
        self.assertTrue(check.endswith('exec -T backend /usr/local/bin/veilpost-api access check-domain --json Console.Example.com'))
        self.assertTrue(any(line.endswith('up -d --wait --wait-timeout 180') for line in commands))
        self.assertLess(commands.index(check), [i for i, line in enumerate(commands) if line.endswith('up -d --wait --wait-timeout 180')][0])
        # The console is checked at the access IP with the system's trusted roots.
        ready = [line for line in self.trace('curl') if line.endswith('https://console.example.com/api/ready')]
        self.assertTrue(ready)
        self.assertTrue(all('--resolve console.example.com:443:127.0.0.1' in line and '--cacert' not in line for line in ready))
        self.assertIn('https://console.example.com', result.stdout)
        self.assertIn('unbind-domain', result.stdout)
        self.assertIn('http://127.0.0.1:23456', result.stdout)
        self.assertNotIn('WARNING', result.stderr)

    def test_bind_domain_warns_about_dns(self):
        for hosts, warning in ((None, 'does not resolve'), ('198.51.100.7    STREAM console.example.com\n', 'resolves to 198.51.100.7')):
            with self.subTest(hosts=hosts):
                shutil.rmtree(self.root / 'veilpost', ignore_errors=True)
                (self.state / 'hosts').unlink(missing_ok=True)
                if hosts:
                    (self.state / 'hosts').write_text(hosts)
                self.covered()
                result = self.manage(self.installation(), 'bind-domain', 'console.example.com', tcp_tables=str(self.root / 'none'))
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn('WARNING: console.example.com ' + warning, result.stderr)
        (self.bin / 'getent').unlink()
        shutil.rmtree(self.root / 'veilpost')
        result = self.manage(self.installation(), 'bind-domain', 'console.example.com', tcp_tables=str(self.root / 'none'))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('getent is missing', result.stderr)

    def test_bind_domain_needs_a_covering_certificate(self):
        directory = self.installation()
        before = (directory / '.env').read_text()
        self.covered(covered=False)
        result = self.manage(directory, 'bind-domain', 'console.example.com', CHECK_RESULT='1')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('No valid certificate covers console.example.com', result.stderr)
        # Unexpected backend output and failed checks change nothing either.
        for output in ('', 'not json', '{"domain":"evil example","covered":true}', '{"domain":"*.example.com","covered":true}'):
            (self.state / 'check').write_text(output + '\n')
            result = self.manage(directory, 'bind-domain', 'console.example.com')
            self.assertNotEqual(result.returncode, 0, output)
        for args in (('bind-domain',), ('bind-domain', 'a.example', 'b.example')):
            self.assertNotEqual(self.manage(directory, *args).returncode, 0, args)
        self.assertEqual((directory / '.env').read_text(), before)
        self.assertFalse(any(' up ' in line for line in self.trace('docker')))

    def test_bind_domain_needs_port_443(self):
        directory = self.installation()
        self.covered()
        table = self.root / 'tcp'
        table.write_text('  sl  local_address rem_address   st\n   0: 00000000:01BB 00000000:0000 0A\n')
        result = self.manage(directory, 'bind-domain', 'console.example.com', tcp_tables=str(table))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('Port 443 is already in use', result.stderr)
        self.assertNotIn('VPN_ACCESS_DOMAIN', (directory / '.env').read_text())

    def test_unbind_domain_restores_the_ip_port_without_the_console(self):
        directory = self.installation(port='443', extra=self.BOUND)
        result = self.manage(directory, 'unbind-domain', tcp_tables=str(self.root / 'none'))
        self.assertEqual(result.returncode, 0, result.stderr)
        settings = self.settings(directory)
        self.assertEqual(settings['VPN_ACCESS_PORT'], '23456')
        self.assertNotIn('VPN_ACCESS_DOMAIN', settings)
        self.assertNotIn('VPN_ACCESS_IP_PORT', settings)
        self.assertEqual(stat.S_IMODE((directory / '.env').stat().st_mode), 0o600)
        # No backend command: recovery works while the domain or certificate is broken.
        self.assertFalse(any(' exec ' in line for line in self.trace('docker')))
        self.assertTrue(any(line.endswith('up -d --wait --wait-timeout 180') for line in self.trace('docker')))
        self.assertIn('The console now answers only at http://127.0.0.1:23456', result.stdout)
        # A retry after an unbind that failed while recreating the stack
        # (.env already in IP mode) still applies the IP settings.
        (self.state / 'docker').unlink()
        (self.state / 'curl').unlink()
        result = self.manage(directory, 'unbind-domain')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('No domain is bound', result.stdout)
        self.assertTrue(any(line.endswith('up -d --wait --wait-timeout 180') for line in self.trace('docker')))
        self.assertTrue(any(line.endswith('http://127.0.0.1:23456/api/ready') for line in self.trace('curl')))
        self.assertIn('The console answers only at http://127.0.0.1:23456', result.stdout)
        self.assertFalse(any(' exec ' in line for line in self.trace('docker')))

    def test_unbind_domain_retry_after_a_failed_recreation(self):
        directory = self.installation(port='443', extra=self.BOUND)
        failed = self.manage(directory, 'unbind-domain', UP_RESULT='1', tcp_tables=str(self.root / 'none'))
        self.assertNotEqual(failed.returncode, 0)
        # .env is already in IP mode while the old containers may still serve the domain.
        self.assertNotIn('VPN_ACCESS_DOMAIN', self.settings(directory))
        retry = self.manage(directory, 'unbind-domain')
        self.assertEqual(retry.returncode, 0, retry.stderr)
        ups = [line for line in self.trace('docker') if line.endswith('up -d --wait --wait-timeout 180')]
        self.assertEqual(len(ups), 2)
        self.assertIn('The console answers only at http://127.0.0.1:23456', retry.stdout)

    def test_unbind_domain_recovers_from_broken_settings(self):
        directory = self.installation(port='443', extra='VPN_ACCESS_DOMAIN=Not A Domain\n')
        self.assertNotEqual(self.manage(directory, 'status').returncode, 0)
        result = self.manage(directory, 'unbind-domain', tcp_tables=str(self.root / 'none'))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('not recorded', result.stdout)
        settings = self.settings(directory)
        self.assertNotIn('VPN_ACCESS_DOMAIN', settings)
        self.assertTrue(10000 <= int(settings['VPN_ACCESS_PORT']) <= 32767)

    def test_unbind_domain_avoids_a_taken_port(self):
        directory = self.installation(port='443', extra=self.BOUND)
        table = self.root / 'tcp'
        table.write_text('  sl  local_address rem_address   st\n   0: 0100007F:5BA0 00000000:0000 0A\n')
        result = self.manage(directory, 'unbind-domain', tcp_tables=str(table))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('in use now', result.stdout)
        self.assertNotEqual(self.settings(directory)['VPN_ACCESS_PORT'], '23456')

    def test_domain_mode_commands(self):
        directory = self.installation(port='443', extra=self.BOUND)
        before = (directory / '.env').read_text()
        result = self.manage(directory, 'set-port', '24000')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('set-port applies to IP access only', result.stderr)
        self.assertEqual((directory / '.env').read_text(), before)
        result = self.manage(directory, 'status')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('Console: https://console.example.com (ready)', result.stdout)
        result = self.manage(directory, 'ca-fingerprint')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('certificate module', result.stdout)
        # set-ip keeps the domain and checks its DNS record against the new IP.
        trie = self.root / 'fib_trie'
        trie.write_text('Main:\n     |-- 192.0.2.10\n        /32 host LOCAL\n')
        (self.state / 'hosts').write_text('127.0.0.1       STREAM console.example.com\n')
        result = self.manage(directory, 'set-ip', '192.0.2.10', fib_trie=str(trie))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('resolves to 127.0.0.1, not to the access IP 192.0.2.10', result.stderr)
        settings = self.settings(directory)
        self.assertEqual((settings['VPN_ACCESS_IP'], settings['VPN_ACCESS_DOMAIN'], settings['VPN_ACCESS_PORT']), ('192.0.2.10', 'console.example.com', '443'))
        self.assertIn('The console now answers only at https://console.example.com', result.stdout)
                # The domain wins over settings in the caller's environment.
        result = self.manage(directory, 'status', VPN_ACCESS_DOMAIN='other.example.com')
        self.assertIn('https://console.example.com', result.stdout)

    def test_setup_links_use_the_domain(self):
        directory = self.installation(port='443', extra=self.BOUND)
        (self.state / 'events').write_text('{"event":"token","token":"domain-fixture","expiresAt":"2099-01-01T00:00:00Z",'
                                           '"url":"https://console.example.com/setup#token=domain-fixture"}\n')
        result = self.manage(directory, 'setup-token', setup_poll='0')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('https://console.example.com/setup#token=domain-fixture', result.stdout)
        self.assertIn('Sign in at https://console.example.com/login', result.stdout)
        self.assertNotIn('ca-fingerprint', result.stdout)
        # A link for the old IP address is not accepted.
        (self.state / 'tokens').unlink()
        (self.state / 'events').write_text('{"event":"token","token":"x","expiresAt":"2099-01-01T00:00:00Z",'
                                           '"url":"http://127.0.0.1:23456/setup#token=x"}\n')
        self.assertIn('Unexpected setup-token output', self.manage(directory, 'setup-token').stderr)


class InstallerTests(ScriptTest):
    def test_distribution_plans(self):
        plans = {
            ('ubuntu', 'debian'): 'packages docker.io docker-compose-v2',
            ('debian', ''): 'repository debian docker-ce docker-ce-cli containerd.io docker-compose-plugin',
            ('fedora', ''): 'packages moby-engine docker-compose',
            ('rocky', 'rhel centos fedora'): 'repository centos docker-ce docker-ce-cli containerd.io docker-compose-plugin',
            ('rhel', 'fedora'): 'repository rhel docker-ce docker-ce-cli containerd.io docker-compose-plugin',
            ('alpine', ''): 'packages docker docker-cli-compose',
            ('arch', ''): 'packages docker docker-compose',
            ('opensuse-leap', 'suse opensuse'): 'packages docker docker-compose',
            ('linuxmint', 'ubuntu debian'): 'packages docker.io docker-compose-v2',
        }
        for (distro, like), plan in plans.items():
            self.assertEqual(self.ok('docker_plan "$1" "$2"', distro, like, script=INSTALLER), plan + '\n', distro)
        for distro, like in (('amzn', 'centos rhel fedora'), ('gentoo', ''), ('kali', 'debian')):
            self.assertNotEqual(self.library('docker_plan "$1" "$2"', distro, like, script=INSTALLER).returncode, 0, distro)
        self.assertEqual(self.ok('compose_plan ubuntu debian', script=INSTALLER), 'packages docker-compose-v2\n')
        self.assertEqual(self.ok('compose_plan debian ""', script=INSTALLER), 'repository debian docker-compose-plugin\n')
        self.assertEqual(self.ok('compose_plan alpine ""', script=INSTALLER), 'packages docker-cli-compose\n')

    def test_package_managers(self):
        for (distro, like), manager in {('ubuntu', 'debian'): 'apt-get', ('alpine', ''): 'apk', ('arch', ''): 'pacman',
                                        ('opensuse-tumbleweed', 'opensuse suse'): 'zypper', ('rocky', 'rhel'): 'yum'}.items():
            self.assertEqual(self.ok('package_manager "$1" "$2"', distro, like, script=INSTALLER), manager + '\n')
        self.assertNotEqual(self.library('package_manager gentoo ""', script=INSTALLER).returncode, 0)

    def test_installation_directories(self):
        for value in ('/opt/veilpost', '/srv/veilpost-2'):
            self.assertEqual(self.library('safe_directory "$1"', value, script=INSTALLER).returncode, 0, value)
        for value in ('opt/veilpost', '/opt/vp space', "/opt/v'p", '/opt/../etc', '/opt/$(id)', '/opt/./x'):
            self.assertNotEqual(self.library('safe_directory "$1"', value, script=INSTALLER).returncode, 0, value)

    def bundle(self):
        bundle = self.root / 'bundle'
        bundle.mkdir(exist_ok=True)
        for name in ('install.sh', 'veilpost', 'compose.yaml', 'database-init.sh'):
            shutil.copy(ROOT / 'deploy' / name, bundle / name)
        return bundle

    def install(self, *args, **extra):
        return subprocess.run(['/bin/sh', str(self.bundle() / 'install.sh'), *args], env=self.env | extra,
                              capture_output=True, text=True, input='')

    def test_install_from_an_unpacked_bundle(self):
        target = self.root / 'opt' / 'veilpost'
        (self.state / 'events').write_text(
            '{"event":"token","token":"install-fixture","expiresAt":"2099-01-01T00:00:00Z","url":"http://127.0.0.1:23456/setup#token=install-fixture"}\n')
        result = self.install('--dir', str(target), '--ip', '127.0.0.1', '--port', '23456', setup_poll='0',
                              VPN_COMPOSE_PROJECT='veilpost-test')
        self.assertEqual(result.returncode, 0, result.stderr)
        env = target / '.env'
        self.assertEqual(stat.S_IMODE(env.stat().st_mode), 0o600)
        self.assertEqual(env.read_text().splitlines()[1:], ['COMPOSE_PROJECT_NAME=veilpost-test', 'VPN_ACCESS_IP=127.0.0.1', 'VPN_ACCESS_PORT=23456',
                                                            'VPN_DATABASE_SUBNET=10.250.250.240/29'])
        self.assertTrue(os.access(target / 'veilpost', os.X_OK))
        self.assertEqual((target / 'compose.yaml').read_text(), (ROOT / 'deploy/compose.yaml').read_text())
        self.assertEqual((target / 'database-init.sh').read_text(), (ROOT / 'deploy/database-init.sh').read_text())
        self.assertEqual(stat.S_IMODE((target / 'database-init.sh').stat().st_mode), 0o644)
        # The database password: written once, readable through the bind
        # mounts, reachable on the host only through the 0700 directory.
        secrets = target / 'secrets'
        self.assertEqual(stat.S_IMODE(secrets.stat().st_mode), 0o700)
        for name in ('database-password', 'database-superuser-password'):
            password = secrets / name
            self.assertEqual(stat.S_IMODE(password.stat().st_mode), 0o644)
            self.assertRegex(password.read_text(), r'^[0-9a-f]{64}\n$')
            self.assertNotIn(password.read_text().strip(), result.stdout + result.stderr)
        self.assertIn('10.250.250.240/29', (target / 'database-hba.conf').read_text())
        commands = [line for line in self.trace('docker') if 'compose' in line]
        self.assertTrue(any(line.endswith('pull --quiet --policy missing') for line in commands))
        self.assertTrue(any(line.endswith('up -d --wait --wait-timeout 180') for line in commands))
        self.assertIn('setup#token=install-fixture', result.stdout)
        self.assertIn('The administrator was created', result.stdout)
        self.assertIn(f'Run the manager as {target}/veilpost', result.stdout)

    def test_reinstall_with_a_database_but_without_its_passwords_stops(self):
        target = self.root / 'veilpost'
        target.mkdir()
        (target / '.env').write_text('COMPOSE_PROJECT_NAME=veilpost-test\nVPN_ACCESS_IP=127.0.0.1\nVPN_ACCESS_PORT=24555\n')
        result = self.install('--dir', str(target), VPN_SETUP_WAIT='false', VOLUME_RESULT='0')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('veilpost-test_database-data exists', result.stderr)
        self.assertIn('restore secrets/ from a backup', result.stderr)
        # Nothing was installed or generated.
        self.assertFalse((target / 'compose.yaml').exists())
        self.assertFalse((target / 'secrets').exists())
        self.assertFalse(any(' up -d ' in line for line in self.trace('docker')))

    def test_reinstall_keeps_the_settings(self):
        target = self.root / 'veilpost'
        target.mkdir()
        (target / '.env').write_text('COMPOSE_PROJECT_NAME=veilpost-test\nVPN_ACCESS_IP=127.0.0.1\nVPN_ACCESS_PORT=24555\n')
        result = self.install('--dir', str(target), '--port', '1', VPN_SETUP_WAIT='false')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('Keeping the settings', result.stdout)
        self.assertIn('VPN_ACCESS_PORT=24555', (target / '.env').read_text())
        # The database volume keeps its password, so a reinstall keeps the file.
        password = (target / 'secrets/database-password').read_text()
        result = self.install('--dir', str(target), VPN_SETUP_WAIT='false')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((target / 'secrets/database-password').read_text(), password)

    def test_reinstall_keeps_a_bound_domain(self):
        target = self.root / 'veilpost'
        target.mkdir()
        settings = ('COMPOSE_PROJECT_NAME=veilpost-test\nVPN_ACCESS_IP=192.0.2.10\nVPN_ACCESS_PORT=443\n'
                    'VPN_ACCESS_DOMAIN=console.example.com\nVPN_ACCESS_IP_PORT=24555\n')
        (target / '.env').write_text(settings)
        result = self.install('--dir', str(target), VPN_SETUP_WAIT='false')
        self.assertEqual(result.returncode, 0, result.stderr)
        # The settings stay; an older file gains the database subnet in use.
        self.assertEqual((target / '.env').read_text(), settings + 'VPN_DATABASE_SUBNET=10.250.250.240/29\n')
        self.assertIn('Starting Veilpost on https://console.example.com', result.stdout)
        self.assertNotIn('internal CA', result.stdout)
        self.assertTrue(any('--resolve console.example.com:443:192.0.2.10' in line for line in self.trace('curl')))

    def test_non_interactive_defaults_and_refusals(self):
        target = self.root / 'veilpost'
        result = self.install('--dir', str(target), VPN_SETUP_WAIT='false', VPN_COMPOSE_PROJECT='veilpost-test')
        self.assertEqual(result.returncode, 0, result.stderr)
        settings = dict(line.split('=', 1) for line in (target / '.env').read_text().splitlines()[1:])
        self.assertEqual(settings['VPN_ACCESS_IP'], '127.0.0.1')
        self.assertTrue(10000 <= int(settings['VPN_ACCESS_PORT']) <= 32767)
        for args in (('--dir', 'relative'), ('--dir', str(self.root / 'x'), '--ip', '0.0.0.0'),
                     ('--dir', str(self.root / 'y'), '--port', '0'), ('--unknown',)):
            result = self.install(*args, VPN_SETUP_WAIT='false')
            self.assertNotEqual(result.returncode, 0, args)
        self.assertFalse((self.root / 'x' / '.env').exists())

    def test_released_installer_needs_its_bundle(self):
        lonely = self.root / 'lonely'
        lonely.mkdir()
        shutil.copy(INSTALLER, lonely / 'install.sh')
        result = subprocess.run(['/bin/sh', str(lonely / 'install.sh'), '--dir', str(self.root / 'z')], env=self.env,
                                capture_output=True, text=True, input='')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('use the installer of a release', result.stderr)


class DatabaseFileTests(ScriptTest):
    def ready(self, directory):
        """An installation whose database files exist, as install.sh leaves them."""
        self.ok('dir=$1; env_file=$1/.env; load_settings; ensure_database_files', str(directory))

    def test_passwords_and_rules_are_written_once(self):
        directory = self.installation(extra='VPN_DATABASE_SUBNET=10.9.8.0/29\n')
        self.ready(directory)
        secrets = directory / 'secrets'
        self.assertEqual(stat.S_IMODE(secrets.stat().st_mode), 0o700)
        passwords = {}
        for name in ('database-password', 'database-superuser-password'):
            path = secrets / name
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o644)
            self.assertRegex(path.read_text(), r'^[0-9a-f]{64}\n$')
            passwords[name] = path.read_text()
        self.assertNotEqual(passwords['database-password'], passwords['database-superuser-password'])
        self.assertEqual(sorted(path.name for path in secrets.iterdir()), sorted(passwords))
        hba = (directory / 'database-hba.conf').read_text()
        self.assertIn('host    veilpost  veilpost  10.9.8.0/29  scram-sha-256\n', hba)
        self.ok('dir=$1; env_file=$1/.env; load_settings; ensure_database_files', str(directory))
        for name, value in passwords.items():
            self.assertEqual((secrets / name).read_text(), value, name)
        (secrets / 'database-password').write_text('')
        result = self.library('dir=$1; env_file=$1/.env; load_settings; ensure_database_files', str(directory))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('not a regular, non-empty file', result.stderr)

    def test_the_subnet_is_saved_and_validated(self):
        directory = self.installation()
        self.ready(directory)
        self.assertIn('VPN_DATABASE_SUBNET=10.250.250.240/29', (directory / '.env').read_text())
        for value in ('10.250.250.240/29', '192.168.0.0/16', '10.0.0.1/32'):
            self.assertEqual(self.library('valid_subnet "$1"', value).returncode, 0, value)
        for value in ('', '10.0.0.0', '10.0.0.0/33', '10.0.0/8', '10.0.0.256/8', '010.0.0.0/8', '10.0.0.0/08', 'fd00::/8', '10.0.0.0/8 x'):
            self.assertNotEqual(self.library('valid_subnet "$1"', value).returncode, 0, value)
        bad = self.root / 'bad'
        bad.mkdir()
        (bad / '.env').write_text('COMPOSE_PROJECT_NAME=veilpost-test\nVPN_ACCESS_IP=127.0.0.1\nVPN_ACCESS_PORT=23456\nVPN_DATABASE_SUBNET=all\n')
        result = self.library('dir=$1; env_file=$1/.env; load_settings', str(bad))
        self.assertIn('Invalid VPN_DATABASE_SUBNET', result.stderr)

    def test_status_fixes_the_mode_of_secrets(self):
        directory = self.installation()
        self.ready(directory)
        secrets = directory / 'secrets'
        secrets.chmod(0o755)
        result = self.manage(directory, 'status')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('Fixed the mode of', result.stdout)
        self.assertEqual(stat.S_IMODE(secrets.stat().st_mode), 0o700)
        self.assertNotIn('Fixed the mode', self.manage(directory, 'status').stdout)

    def test_unsafe_secrets_stop_every_command(self):
        directory = self.installation()
        self.ready(directory)
        secrets = directory / 'secrets'
        # A directory of another user, or one whose mode this user cannot fix.
        foreign = 'owner_of() { case "$1" in */secrets) echo 4242 ;; *) echo 1000 ;; esac; }; effective_uid() { echo 1000; }'
        result = self.library(f'dir=$1; {foreign}; validate_secrets', str(directory))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('does not belong to the owner of', result.stderr)
        secrets.chmod(0o750)
        result = self.library('dir=$1; chmod() { return 1; }; validate_secrets', str(directory))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('must be mode 0700', result.stderr)
        secrets.chmod(0o700)
        # A symbolic link is refused before anything is read through it.
        moved = self.root / 'elsewhere'
        secrets.rename(moved)
        secrets.symlink_to(moved)
        for command in ('status', 'start'):
            result = self.manage(directory, command)
            self.assertNotEqual(result.returncode, 0, command)
            self.assertIn('is a symbolic link', result.stderr, command)
        self.assertFalse(any('up -d' in line for line in self.trace('docker')))

    def test_a_password_is_never_replaced(self):
        directory = self.installation()
        (directory / 'secrets').mkdir(mode=0o700)
        existing = directory / 'secrets/database-password'
        existing.write_text('restored-from-a-backup\n')
        self.ready(directory)
        self.assertEqual(existing.read_text(), 'restored-from-a-backup\n')
        self.assertEqual([path.name for path in (directory / 'secrets').iterdir() if path.name.startswith('.')], [])

    def test_an_existing_database_volume_needs_its_passwords(self):
        # The volume was initialized with the old passwords; new ones would
        # lock the backend out, so nothing changes.
        directory = self.installation()
        compose = (directory / 'compose.yaml').read_text()
        for command in ('start', 'status'):
            result = self.manage(directory, command, VOLUME_RESULT='0')
            if command == 'start':
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('restore secrets/ from a backup', result.stderr)
        self.assertFalse((directory / 'secrets').exists())
        result = self.manage(directory, 'upgrade', 'v0.2.0', VOLUME_RESULT='0')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('restore secrets/ from a backup', result.stderr)
        self.assertFalse(any('releases/download' in line for line in self.trace('curl')))
        self.assertEqual((directory / 'compose.yaml').read_text(), compose)
        self.assertFalse((directory / 'secrets').exists())
        # With the volume gone, a start creates new passwords.
        self.assertEqual(self.manage(directory, 'start').returncode, 0)
        self.assertTrue((directory / 'secrets/database-password').is_file())

    def test_upgrade_checks_the_secrets_before_downloading(self):
        text = MANAGER.read_text()
        upgrade = text[text.index('upgrade() {'):text.index('# install_files SOURCE')]
        self.assertLess(upgrade.index('require_existing_secrets'), upgrade.index('curl'))
        self.assertLess(upgrade.index('install_files'), upgrade.index('start_stack'))
        self.assertIn('database-init.sh', upgrade)
        start = text[text.index('start_stack() {'):text.index('# apply_access')]
        self.assertLess(start.index('require_existing_secrets'), start.index('ensure_database_files'))
        self.assertLess(start.index('ensure_database_files'), start.index('compose up'))

    def test_logs_of_the_database(self):
        directory = self.installation()
        result = self.manage(directory, 'logs', 'database')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(any(line.endswith('logs --tail 100 database') for line in self.trace('docker')))
        self.assertNotEqual(self.manage(directory, 'logs', 'other').returncode, 0)


if __name__ == '__main__':
    unittest.main()
