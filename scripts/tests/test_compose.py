from contextlib import redirect_stdout
from datetime import datetime, timedelta, timezone
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import compose

START = datetime(2026, 11, 29, 12, 0, tzinfo=timezone.utc)


def token_event(token, minutes=15):
    return {'event': 'token', 'token': token, 'expiresAt': (START + timedelta(minutes=minutes)).isoformat().replace('+00:00', 'Z')}


class AccessTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.file = Path(temporary.name) / 'dev-access.env'
        patcher = patch.object(compose, 'ACCESS_FILE', self.file)
        patcher.start()
        self.addCleanup(patcher.stop)
        environment = patch.dict(os.environ, {}, clear=False)
        environment.start()
        self.addCleanup(environment.stop)
        for name in ('VPN_ACCESS_IP', 'FRONTEND_PORT', 'CI'):
            os.environ.pop(name, None)

    def test_only_addresses_of_this_host_are_accepted(self):
        self.assertEqual(compose.check_ip(' 127.0.0.1 '), '127.0.0.1')
        for value in ('0.0.0.0', '::', '224.0.0.1', 'console.example', '192.0.2.10'):
            with self.assertRaises(ValueError, msg=value):
                compose.check_ip(value)

    def test_ports(self):
        self.assertEqual(compose.check_port('8443'), 8443)
        for value in ('0', '03000', '65536', 'http', '-1'):
            with self.assertRaises(ValueError, msg=value):
                compose.check_port(value)
        self.assertGreater(compose.free_port('127.0.0.1'), 0)

    def test_first_start_asks_once_and_remembers_the_ip(self):
        with patch.object(compose, 'interactive', return_value=True), \
                patch.object(compose, 'ask_ip', return_value='127.0.0.1') as ask:
            self.assertEqual(compose.access(ask=True), ('127.0.0.1', 3000))
            self.assertEqual(compose.read_access(), '127.0.0.1')
            self.assertEqual(compose.access(ask=True), ('127.0.0.1', 3000))
        self.assertEqual(ask.call_count, 1)

    def test_without_a_terminal_loopback_is_used(self):
        with patch.object(compose, 'interactive', return_value=False), \
                patch.object(compose, 'ask_ip') as ask:
            self.assertEqual(compose.access(ask=True), ('127.0.0.1', 3000))
        ask.assert_not_called()

    def test_environment_overrides_and_random_port(self):
        os.environ.update(VPN_ACCESS_IP='127.0.0.1', FRONTEND_PORT='0')
        ip, port = compose.access(ask=True)
        self.assertEqual(ip, '127.0.0.1')
        self.assertNotEqual(port, 3000)
        os.environ['VPN_ACCESS_IP'] = '192.0.2.10'
        with self.assertRaises(ValueError):
            compose.access(ask=True)
        self.assertEqual(compose.read_access(), '127.0.0.1')

    def test_prompt_repeats_until_valid(self):
        answers = iter(['not-an-ip', '0.0.0.0', ''])
        with redirect_stdout(io.StringIO()) as output:
            self.assertEqual(compose.ask_ip(lambda _: next(answers)), '127.0.0.1')
        self.assertIn('Not an IP address', output.getvalue())


class SetupWaitTests(unittest.TestCase):
    def run_wait(self, events, required, clock_values):
        clock = iter(clock_values)
        with patch.object(compose, 'issue_token', side_effect=events) as issue, \
                patch.object(compose, 'setup_required', side_effect=required), \
                patch.object(compose.time, 'sleep'), \
                patch.object(compose.webbrowser, 'open') as browser, \
                redirect_stdout(io.StringIO()) as output:
            printed = compose.wait_for_setup('http://127.0.0.1:3000', open_browser=True, clock=lambda: next(clock))
        return printed, output.getvalue(), issue, browser

    def test_expired_links_are_renewed_until_setup_completes(self):
        printed, output, issue, browser = self.run_wait(
            [token_event('first'), token_event('second', 30)], [True, True, False],
            [START + timedelta(minutes=1), START + timedelta(minutes=15)])
        self.assertTrue(printed)
        self.assertEqual(issue.call_count, 2)
        self.assertIn('http://127.0.0.1:3000/setup#token=first', output)
        self.assertIn('The previous link expired', output)
        self.assertIn('http://127.0.0.1:3000/setup#token=second', output)
        self.assertIn('Sign in at http://127.0.0.1:3000/login', output)
        browser.assert_called_once_with('http://127.0.0.1:3000/setup#token=first', new=2)

    def test_an_existing_administrator_prints_no_link(self):
        printed, output, _, browser = self.run_wait([{'event': 'complete'}], [], [])
        self.assertFalse(printed)
        self.assertNotIn('#token=', output)
        browser.assert_not_called()

    def test_ctrl_c_reports_how_long_the_link_stays_valid(self):
        with patch.object(compose, 'issue_token', return_value=token_event('first')), \
                patch.object(compose, 'setup_required', return_value=True), \
                patch.object(compose.time, 'sleep', side_effect=KeyboardInterrupt), \
                redirect_stdout(io.StringIO()) as output:
            with self.assertRaises(SystemExit) as stopped:
                compose.wait_for_setup('http://127.0.0.1:3000')
        self.assertEqual(stopped.exception.code, 130)
        expected = (START + timedelta(minutes=15)).astimezone()
        self.assertIn(f'stays valid until {expected:%H:%M:%S %Z}', output.getvalue())

    def test_unexpected_output_is_rejected(self):
        for line in ('{"event":"token"}', '{"event":"other"}', 'not json'):
            with self.assertRaises(ValueError, msg=line):
                compose.parse_event(line)
        self.assertEqual(compose.parse_event(json.dumps(token_event('x')))['token'], 'x')


if __name__ == '__main__':
    unittest.main()
