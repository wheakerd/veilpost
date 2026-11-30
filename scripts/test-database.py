"""Run a command against one disposable PostgreSQL container.

    python3 scripts/test-database.py -- COMMAND [ARGUMENT ...]

Starts the pinned PostgreSQL image as the current user, with its data on
tmpfs and its port published on 127.0.0.1 only, and runs COMMAND with
VPN_TEST_DATABASE_ADDR, VPN_TEST_DATABASE_USER and
VPN_TEST_DATABASE_PASSWORD_FILE set. Go tests and the browser-test backend
create and drop their own databases in it. The container and its password
file are removed when COMMAND ends, fails, or this script receives SIGINT or
SIGTERM. Inside another run (the variables already set) it only runs
COMMAND. `make test`, `make check` and `make -C app/backend test` use it.
"""
import os
import subprocess
import sys

from tooling import test_database


def main(arguments):
    if arguments[:1] != ['--'] or len(arguments) < 2:
        print(__doc__.strip(), file=sys.stderr)
        return 2
    try:
        with test_database() as variables:
            return subprocess.run(arguments[1:], env=dict(os.environ, **variables)).returncode
    except KeyboardInterrupt:
        return 130


if __name__ == '__main__':
    try:
        sys.exit(main(sys.argv[1:]))
    except (OSError, RuntimeError, subprocess.SubprocessError) as error:
        print(f'ERROR: {error}', file=sys.stderr)
        sys.exit(1)
