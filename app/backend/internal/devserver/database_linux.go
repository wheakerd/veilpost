package devserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// DatabaseImage is the PostgreSQL image of native mode. compose.yaml,
// deploy/compose.yaml and scripts/tooling.py pin the same reference, and
// scripts/tests/test_database.py checks that they agree.
const DatabaseImage = "docker.io/library/postgres:18.7-alpine3.24@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71"

// NativeDatabase names the native-mode database container and its volume.
const NativeDatabase = "veilpost-native-database"

// checkoutLabel marks the container and the volume with the checkout that
// created them; this checkout adopts, stops and removes only its own.
const checkoutLabel = "veilpost.checkout"

// databaseHBA is the database's access rules, which it loads read-only at
// every start. scripts/tooling.py (database_hba) and deploy/veilpost write
// the same text; scripts/tests/test_database.py checks that they agree.
func databaseHBA(clients string) string {
	return "# Written by Veilpost; the database loads it read-only at every start.\n" +
		"# TYPE  DATABASE  USER      ADDRESS  METHOD\n" +
		"local   all       postgres           trust\n" +
		"local   all       all                scram-sha-256\n" +
		"host    veilpost  veilpost  " + clients + "  scram-sha-256\n"
}

// Database is the PostgreSQL server behind the native backend.
type Database interface {
	// Start runs the server if needed and returns the VPN_DATABASE_*
	// variables the backend connects with, and whether this call created
	// or started the container.
	Start(ctx context.Context) (env []string, started bool, err error)
	// Stop stops the server and keeps its data.
	Stop() error
	// Status describes the server and reports whether it accepts
	// connections.
	Status(ctx context.Context) (string, bool)
}

// containerDatabase runs PostgreSQL as a Docker container with the hardening
// of the production stack. Its data lives in the Docker volume of the same
// name, its port is published on 127.0.0.1 only, and its passwords and
// access rules are files under .runtime/native/, which only this user can
// reach.
type containerDatabase struct {
	name     string
	checkout string
	runtime  string
	initFile string
	output   io.Writer
}

func newContainerDatabase(repository string, output io.Writer) *containerDatabase {
	checkout, err := filepath.Abs(repository)
	if err != nil {
		checkout = repository
	}
	return &containerDatabase{
		name:     NativeDatabase,
		checkout: checkout,
		runtime:  filepath.Join(checkout, ".runtime/native"),
		initFile: filepath.Join(checkout, "deploy/database-init.sh"),
		output:   output,
	}
}

func (d *containerDatabase) file(name string) string { return filepath.Join(d.runtime, name) }

// files writes both passwords once and the access rules on every start.
// The passwords are 0644 in a 0700 directory, so the container's user reads
// them through its bind mounts and other host users cannot reach them; the
// volume keeps the passwords it was created with, so an existing file is
// never replaced. A link or a directory of another user is refused.
func (d *containerDatabase) files() error {
	if err := os.MkdirAll(filepath.Dir(d.runtime), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(d.runtime, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(d.runtime)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must be a directory", d.runtime)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("%s belongs to another user", d.runtime)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(d.runtime, 0o700); err != nil {
			return err
		}
	}
	for _, name := range []string{"database-password", "database-superuser-password"} {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return err
		}
		if err := publishOnce(d.file(name), []byte(hex.EncodeToString(secret)+"\n")); err != nil {
			return err
		}
	}
	// Published at 127.0.0.1, connections arrive from the bridge's gateway.
	return publish(d.file("pg_hba.conf"), []byte(databaseHBA("all")))
}

// publishOnce writes data to path through a unique temporary file and a
// hard link, which never replaces an existing file.
func publishOnce(path string, data []byte) error {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("%s is not a regular, non-empty file; restore it or remove it", path)
		}
		return nil
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".publish-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return err
	}
	if err := errors.Join(temporary.Chmod(0o644), temporary.Close()); err != nil {
		return err
	}
	if err := os.Link(temporary.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

// publish replaces path atomically; for files that are not secrets.
func publish(path string, data []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".publish-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return err
	}
	if err := errors.Join(temporary.Chmod(0o644), temporary.Close()); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

func docker(ctx context.Context, arguments ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", arguments...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if errors.Is(err, exec.ErrNotFound) {
			message = "the docker command is not installed"
		}
		return "", fmt.Errorf("docker %s: %s", arguments[0], message)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// owned reports whether a container or volume named d.name exists and
// whether it carries this checkout's label. A container or volume of
// another checkout, or one without the label, is never adopted.
func (d *containerDatabase) owned(ctx context.Context, kind string) (exists bool, err error) {
	labels := ".Labels"
	if kind == "container" {
		labels = ".Config.Labels"
	}
	label, err := docker(ctx, kind, "inspect", "--format", `{{index `+labels+` "`+checkoutLabel+`"}}`, d.name)
	if err != nil {
		return false, nil
	}
	if label != d.checkout {
		return true, fmt.Errorf("the Docker %s %s belongs to another checkout (%q); remove it or stop native mode there", kind, d.name, label)
	}
	return true, nil
}

// state is "running", "exited" and so on, or "" without a container.
func (d *containerDatabase) state(ctx context.Context) string {
	state, err := docker(ctx, "container", "inspect", "--format", "{{.State.Status}}", d.name)
	if err != nil {
		return ""
	}
	return state
}

func (d *containerDatabase) Start(ctx context.Context) ([]string, bool, error) {
	if _, err := docker(ctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		return nil, false, fmt.Errorf("native mode runs PostgreSQL in Docker, and Docker is not available: %w", err)
	}
	if err := d.files(); err != nil {
		return nil, false, fmt.Errorf("database files: %w", err)
	}
	volume, err := d.owned(ctx, "volume")
	if err != nil {
		return nil, false, err
	}
	if !volume {
		if _, err := docker(ctx, "volume", "create", "--label", checkoutLabel+"="+d.checkout, d.name); err != nil {
			return nil, false, err
		}
	}
	container, err := d.owned(ctx, "container")
	if err != nil {
		return nil, false, err
	}
	started := false
	switch {
	case !container:
		if _, err := docker(ctx, "run", "--detach", "--name", d.name, "--label", checkoutLabel+"="+d.checkout,
			"--user", "70:70", "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
			"--tmpfs", "/tmp", "--tmpfs", "/var/run/postgresql",
			"--volume", d.name+":/var/lib/postgresql",
			"--volume", d.file("database-superuser-password")+":/run/secrets/database-superuser-password:ro,z",
			"--volume", d.file("database-password")+":/run/secrets/database-password:ro,z",
			"--volume", d.file("pg_hba.conf")+":/etc/postgresql/pg_hba.conf:ro,z",
			"--volume", d.initFile+":/docker-entrypoint-initdb.d/10-veilpost.sh:ro,z",
			"--env", "POSTGRES_USER=postgres", "--env", "POSTGRES_PASSWORD_FILE=/run/secrets/database-superuser-password",
			"--env", "POSTGRES_INITDB_ARGS=--auth-local=trust --auth-host=scram-sha-256",
			"--publish", "127.0.0.1::5432", DatabaseImage,
			"postgres", "-c", "hba_file=/etc/postgresql/pg_hba.conf"); err != nil {
			return nil, false, err
		}
		started = true
		fmt.Fprintf(d.output, "database: created %s (volume %s)\n", d.name, d.name)
	case d.state(ctx) != "running":
		if _, err := docker(ctx, "start", d.name); err != nil {
			return nil, false, err
		}
		started = true
	}
	if err := d.waitReady(ctx); err != nil {
		return nil, started, err
	}
	port, err := d.port(ctx)
	if err != nil {
		return nil, started, err
	}
	fmt.Fprintf(d.output, "database: RUNNING 127.0.0.1:%d (%s)\n", port, d.name)
	return []string{"VPN_DATABASE_HOST=127.0.0.1", "VPN_DATABASE_PORT=" + strconv.Itoa(port),
		"VPN_DATABASE_NAME=veilpost", "VPN_DATABASE_USER=veilpost", "VPN_DATABASE_PASSWORD_FILE=" + d.file("database-password")}, started, nil
}

// waitReady waits for the final server, the first one to listen on TCP.
// The probe runs inside the container on the local socket, and the port is
// checked from the host.
func (d *containerDatabase) waitReady(ctx context.Context) error {
	wait, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		if _, err := docker(wait, "exec", d.name, "pg_isready", "-q", "-h", "/var/run/postgresql", "-U", "postgres", "-d", "postgres"); err == nil {
			if port, err := d.port(wait); err == nil {
				if connection, err := (&net.Dialer{Timeout: time.Second}).DialContext(wait, "tcp", net.JoinHostPort(loopback, strconv.Itoa(port))); err == nil {
					connection.Close()
					return nil
				}
			}
		}
		if d.state(ctx) != "running" {
			return fmt.Errorf("the database container stopped; inspect `docker logs %s`", d.name)
		}
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("the database did not become ready; inspect `docker logs %s`", d.name)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (d *containerDatabase) port(ctx context.Context) (int, error) {
	published, err := docker(ctx, "port", d.name, "5432/tcp")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(published)
	if len(fields) == 0 {
		return 0, fmt.Errorf("the database publishes no port")
	}
	host, port, err := net.SplitHostPort(fields[0])
	number, convErr := strconv.Atoi(port)
	if err != nil || convErr != nil || host != loopback || !validPort(number) {
		return 0, fmt.Errorf("unexpected database port %q", published)
	}
	return number, nil
}

// Stop removes this checkout's container and keeps the volume, so the next
// start uses the current image with the same data.
func (d *containerDatabase) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	exists, err := d.owned(ctx, "container")
	if err != nil {
		return err
	}
	if !exists {
		fmt.Fprintln(d.output, "database: STOPPED")
		return nil
	}
	if _, err := docker(ctx, "stop", "--timeout", "30", d.name); err != nil {
		return err
	}
	if _, err := docker(ctx, "rm", d.name); err != nil {
		return err
	}
	fmt.Fprintf(d.output, "database: STOPPED (data kept in volume %s)\n", d.name)
	return nil
}

func (d *containerDatabase) Status(ctx context.Context) (string, bool) {
	exists, err := d.owned(ctx, "container")
	if err != nil {
		return "database: " + err.Error(), false
	}
	if !exists || d.state(ctx) != "running" {
		return "database: STOPPED", false
	}
	port, err := d.port(ctx)
	if err != nil {
		return "database: NOT READY", false
	}
	if _, err := docker(ctx, "exec", d.name, "pg_isready", "-q", "-h", "/var/run/postgresql", "-U", "postgres", "-d", "postgres"); err != nil {
		return fmt.Sprintf("database: NOT READY 127.0.0.1:%d", port), false
	}
	return fmt.Sprintf("database: RUNNING 127.0.0.1:%d (%s)", port, d.name), true
}
