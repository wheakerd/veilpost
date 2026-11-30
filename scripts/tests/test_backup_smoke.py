import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / 'backup-smoke.py'


class GuardTests(unittest.TestCase):
    """backup-smoke.py installs and removes Compose projects, so it must stop
    before any Docker call unless it runs as the disposable CI project."""

    def run_script(self, **environment):
        with tempfile.TemporaryDirectory() as temporary:
            # A PATH without docker: reaching a Docker call would fail
            # differently from the guards checked here.
            env = {'PATH': temporary, **environment}
            result = subprocess.run([sys.executable, str(SCRIPT), str(Path(temporary) / 'work')],
                                    env=env, capture_output=True, text=True, timeout=30)
            self.assertFalse((Path(temporary) / 'work').exists(), 'the guard ran after creating the work directory')
        self.assertNotEqual(result.returncode, 0)
        return result.stderr

    def test_refuses_outside_ci(self):
        self.assertIn('VPN_COMPOSE_PROJECT=veilpost-ci-backup', self.run_script(VPN_COMPOSE_PROJECT='veilpost-ci-backup'))

    def test_refuses_another_project(self):
        for project in ('veilpost-dev', 'veilpost', 'veilpost-ci', 'veilpost-ci-prod', ''):
            with self.subTest(project=project):
                self.assertIn('only runs with CI=true', self.run_script(CI='true', VPN_COMPOSE_PROJECT=project))

    def test_needs_the_local_images(self):
        self.assertIn('VPN_BACKEND_IMAGE', self.run_script(CI='true', VPN_COMPOSE_PROJECT='veilpost-ci-backup'))

    def test_refuses_optimized_python(self):
        result = subprocess.run([sys.executable, '-O', str(SCRIPT), 'work'], env={'PATH': os.environ.get('PATH', ''), 'CI': 'true',
                                'VPN_COMPOSE_PROJECT': 'veilpost-ci-backup'}, capture_output=True, text=True, timeout=30)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('without python -O', result.stderr)


if __name__ == '__main__':
    unittest.main()
