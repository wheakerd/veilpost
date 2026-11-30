package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wheakerd/veilpost/app/backend/internal/access"
	"github.com/wheakerd/veilpost/app/backend/internal/apps"
	"github.com/wheakerd/veilpost/app/backend/internal/auth"
	"github.com/wheakerd/veilpost/app/backend/internal/backup"
	"github.com/wheakerd/veilpost/app/backend/internal/certs"
	"github.com/wheakerd/veilpost/app/backend/internal/config"
	"github.com/wheakerd/veilpost/app/backend/internal/database"
	"github.com/wheakerd/veilpost/app/backend/internal/httpserver"
	"github.com/wheakerd/veilpost/app/backend/internal/nodes"
	"github.com/wheakerd/veilpost/app/backend/internal/proxy"
	"github.com/wheakerd/veilpost/app/backend/internal/setup"
)

var version = "dev"
var commit = "unknown"

func main() {
	if len(os.Args) > 1 {
		if command, exists := adminCommands[os.Args[1]]; exists {
			if err := command(os.Args[2:]); errors.Is(err, errInterrupted) {
				os.Exit(130)
			} else if errors.Is(err, access.ErrNotCovered) {
				os.Exit(1)
			} else if err != nil {
				slog.Error(os.Args[1]+" failed", "error", err)
				os.Exit(1)
			}
			return
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if !healthy() {
			os.Exit(1)
		}
		return
	}
	showVersion := flag.Bool("version", false, "print build version and commit")
	listenFile := flag.String("listen-file", "", "write the bound IP, port and PID to an absolute JSON path")
	flag.Parse()
	if *showVersion {
		fmt.Printf("veilpost-api %s (%s)\n", version, commit)
		return
	}
	if err := run(*listenFile); err != nil {
		slog.Error("backend stopped", "error", err)
		os.Exit(1)
	}
}

func run(listenFile string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))
	slog.SetDefault(logger)
	gin.SetMode(gin.ReleaseMode)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The stack starts the database next to the backend, so the backend
	// waits for it instead of failing on its first connection attempt.
	logger.Info("waiting for the database", "address", cfg.Database.Address())
	authentication, err := openService(ctx, cfg, serverDatabaseWait)
	if err != nil {
		return fmt.Errorf("initialize storage: %w", err)
	}
	defer authentication.Close()

	go pruneExpired(ctx, authentication, logger)
	// Certificate issuance and renewal run in their own scheduler; Stop
	// cancels running jobs before the database closes.
	certService := certs.New(authentication, logger)
	certService.SetBoundDomain(cfg.AccessDomain)
	if cfg.ProxyAdmin != "" {
		// The production stack's Caddy proxy is configured only by this
		// process, through its admin API on the internal network. With a
		// bound domain it serves the certificate that currently covers it.
		manager, err := proxy.New(proxy.Options{
			AdminURL: cfg.ProxyAdmin, Site: proxy.Site{IP: cfg.AccessIP, Domain: cfg.AccessDomain}, Logger: logger,
			Certificate: func(ctx context.Context) (*proxy.Certificate, error) {
				served, err := certService.ServedCertificate(ctx, cfg.AccessDomain)
				if err != nil || served == nil {
					return nil, err
				}
				return &proxy.Certificate{Chain: served.Chain, Key: served.Key, NotAfter: served.NotAfter}, nil
			},
		})
		if err != nil {
			return fmt.Errorf("configure the proxy: %w", err)
		}
		certService.OnChange(manager.Trigger)
		go manager.Run(ctx)
	}
	authHandler := &auth.Handler{Service: authentication, Development: cfg.Development, PublicOrigin: cfg.PublicOrigin, AccessHost: cfg.AccessHost, Logger: logger,
		Build: backup.Application{Version: version, Commit: commit}}
	nodeService := nodes.New(authentication)
	catalog, err := apps.LoadCatalog()
	if err != nil {
		return fmt.Errorf("load app catalog: %w", err)
	}
	certService.Start(ctx)
	defer certService.Stop(cfg.ShutdownTimeout)
	server := httpserver.New(cfg.HTTPAddr, httpserver.NewRouter(logger, cfg.TrustedProxies, httpserver.Handlers{
		Auth:  authHandler,
		Nodes: &nodes.Handler{Service: nodeService, Auth: authHandler, Logger: logger},
		Apps:  &apps.Handler{Service: apps.New(authentication, catalog), Auth: authHandler, Logger: logger},
		Certs: &certs.Handler{Service: certService, Auth: authHandler, Logger: logger},
	}))
	// Answer waiting agent long polls so graceful shutdown can drain them.
	server.RegisterOnShutdown(nodeService.Shutdown)
	listener, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer listener.Close()
	if listenFile != "" {
		cleanup, err := httpserver.WriteListenInfo(listenFile, listener.Addr())
		if err != nil {
			return fmt.Errorf("write listen information: %w", err)
		}
		defer cleanup()
	}
	logger.Info("backend listening", "address", listener.Addr().String())
	if err := httpserver.Serve(ctx, server, listener, cfg.ShutdownTimeout); err != nil {
		return err
	}
	logger.Info("backend stopped")
	return nil
}

// healthy checks readiness through the configured listener, using loopback
// when the service listens on every interface.
func healthy() bool {
	cfg, err := config.Load()
	if err != nil {
		return false
	}
	host, port, err := net.SplitHostPort(cfg.HTTPAddr)
	if err != nil || port == "0" {
		return false
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 2 * time.Second}
	response, err := client.Get("http://" + net.JoinHostPort(host, port) + "/api/ready")
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode == http.StatusOK
}

// pruneExpired removes expired authentication state, node enrollment tokens
// and agent nonces at startup and hourly.
func pruneExpired(ctx context.Context, service *auth.Service, logger *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := service.Prune(ctx); err != nil && ctx.Err() == nil {
			logger.Error("expired authentication state cleanup failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Local administrator commands. Each needs access to the data directory and
// never accepts a password as an argument or environment variable.
var adminCommands = map[string]func([]string) error{
	"admin-create": func(args []string) error {
		username, password, err := adminInput("admin-create", args, true)
		if err != nil {
			return err
		}
		return withService(func(service *auth.Service) error {
			if err := service.CreateUser(context.Background(), username, password); err != nil {
				return err
			}
			fmt.Println("Account created.")
			return nil
		})
	},
	"setup-token": setupToken,
	// access check-domain DOMAIN: whether a valid certificate covers DOMAIN,
	// run by `veilpost bind-domain` before it binds the domain.
	"access": func(args []string) error {
		return access.Run(context.Background(), func() (*certs.Service, func(), error) {
			cfg, err := config.Load()
			if err != nil {
				return nil, nil, err
			}
			service, err := openService(context.Background(), cfg, commandDatabaseWait)
			if err != nil {
				return nil, nil, err
			}
			discard := slog.New(slog.NewTextHandler(io.Discard, nil))
			return certs.New(service, discard), func() { service.Close() }, nil
		}, os.Stdout, args)
	},
	"admin-reset-password": func(args []string) error {
		username, password, err := adminInput("admin-reset-password", args, true)
		if err != nil {
			return err
		}
		return withService(func(service *auth.Service) error {
			if err := service.ResetPassword(context.Background(), username, password); err != nil {
				return err
			}
			fmt.Println("Password reset; all sessions of the account were revoked.")
			return nil
		})
	},
	"admin-reset-two-factor": func(args []string) error {
		username, _, err := adminInput("admin-reset-two-factor", args, false)
		if err != nil {
			return err
		}
		return withService(func(service *auth.Service) error {
			if err := service.ResetTwoFactor(context.Background(), username); err != nil {
				return err
			}
			fmt.Println("Two-step verification removed; all sessions of the account were revoked.")
			return nil
		})
	},
}

// errInterrupted ends a command stopped with Ctrl+C or SIGTERM (exit 130).
var errInterrupted = errors.New("interrupted")

// setupToken issues a first-run setup token and prints its link; --wait
// keeps renewing it until an administrator exists.
func setupToken(args []string) error {
	flags := flag.NewFlagSet("setup-token", flag.ContinueOnError)
	wait := flags.Bool("wait", false, "wait until an administrator exists, printing a new link whenever one expires")
	jsonOutput := flags.Bool("json", false, "print one JSON event per line")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected arguments")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return withService(func(service *auth.Service) error {
		err := setup.Run(ctx, service, os.Stdout, setup.Options{Wait: *wait, JSON: *jsonOutput, Origin: cfg.PublicOrigin})
		if ctx.Err() != nil {
			return errInterrupted
		}
		return err
	})
}

func adminInput(name string, args []string, needsPassword bool) (string, string, error) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	username := flags.String("username", "", "account name")
	stdin := false
	if needsPassword {
		flags.BoolVar(&stdin, "password-stdin", false, "read password from standard input")
	}
	if err := flags.Parse(args); err != nil {
		return "", "", err
	}
	if flags.NArg() > 0 {
		return "", "", fmt.Errorf("unexpected arguments")
	}
	if !needsPassword {
		return *username, "", nil
	}
	if !stdin {
		return "", "", fmt.Errorf("use --password-stdin; passwords must not be command-line arguments")
	}
	// Read at most one line of a bounded size; longer input is rejected, not truncated.
	line, err := bufio.NewReader(io.LimitReader(os.Stdin, 1025)).ReadString('\n')
	if err != nil && (line == "" || len(line) > 1024) {
		return "", "", fmt.Errorf("password input is required and must not exceed 1024 bytes")
	}
	return *username, strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), nil
}

func withService(action func(*auth.Service) error) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	service, err := openService(context.Background(), cfg, commandDatabaseWait)
	if err != nil {
		return err
	}
	defer service.Close()
	return action(service)
}

// How long the server and the local commands wait for the database to
// accept connections.
const (
	serverDatabaseWait  = 2 * time.Minute
	commandDatabaseWait = 15 * time.Second
)

// openService connects to the database, migrates it and opens the
// authentication store with master.key from the data directory.
func openService(ctx context.Context, cfg config.Config, wait time.Duration) (*auth.Service, error) {
	db, err := database.Open(ctx, cfg.Database, wait)
	if err != nil {
		return nil, err
	}
	return auth.Open(ctx, cfg.DataDir, db)
}
