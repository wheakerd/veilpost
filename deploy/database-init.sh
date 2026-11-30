# Veilpost database initialization. The official postgres image runs this
# file once, when it initializes an empty data volume; it never runs again.
# It is sourced by the image's entrypoint, which has already created the
# cluster with the superuser "postgres" (its own password, from
# POSTGRES_PASSWORD_FILE) and runs a temporary server on the local socket.
#
# It creates the role the backend connects as, with the password from
# /run/secrets/database-password, and the role's database, and lets the
# role set the two logging parameters a restore lowers. The access rules
# are not written here: the server always loads them from the read-only
# file named by its `hba_file` setting, at every start, so an interrupted
# initialization never leaves wider rules behind.

veilpost_init() {
    veilpost_password_file=/run/secrets/database-password
    if [ ! -f "$veilpost_password_file" ] || [ ! -s "$veilpost_password_file" ]; then
        printf 'database-init.sh: %s is missing or empty\n' "$veilpost_password_file" >&2
        return 1
    fi
    # The password goes from its file into a psql variable; it is never on a
    # command line or in an environment variable. The session logs neither
    # the statement nor, if it fails, the statement text, and psql reports
    # errors tersely, without echoing the statement.
    psql -v ON_ERROR_STOP=1 --no-psqlrc --quiet --username postgres --dbname postgres <<'SQL'
\set VERBOSITY terse
\set SHOW_CONTEXT never
SET log_statement = 'none';
SET log_min_error_statement = 'panic';
SET log_min_duration_statement = -1;
\set veilpost_password `head -n 1 /run/secrets/database-password`
CREATE ROLE veilpost LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD :'veilpost_password';
\unset veilpost_password
CREATE DATABASE veilpost OWNER veilpost;
REVOKE ALL ON DATABASE veilpost FROM PUBLIC;
GRANT CONNECT, TEMPORARY ON DATABASE veilpost TO veilpost;
-- A restore lowers these for its own transaction, so an error that quotes
-- a rejected row of a backup never reaches the server log.
GRANT SET ON PARAMETER log_min_messages, log_min_error_statement TO veilpost;
SQL
}

# Every step returns on failure by itself, because the entrypoint's errexit
# does not apply inside a tested function. A failure stops the
# initialization; the server then starts with the read-only access rules
# but without the backend role, and the volume must be removed and
# initialized again.
if veilpost_init; then
    unset -f veilpost_init
    unset veilpost_password_file
else
    unset -f veilpost_init
    unset veilpost_password_file
    return 1
fi
