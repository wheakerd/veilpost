package database_test

import (
	"context"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/wheakerd/veilpost/app/backend/internal/database"
	"github.com/wheakerd/veilpost/app/backend/tests/internal/testdb"
)

// listen starts a TCP server on loopback that handles each connection.
func listen(t *testing.T, handle func(net.Conn)) (string, int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	t.Cleanup(func() { listener.Close(); wait.Wait() })
	wait.Add(1)
	go func() {
		defer wait.Done()
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			wait.Add(1)
			go func() { defer wait.Done(); handle(connection) }()
		}
	}()
	address := listener.Addr().(*net.TCPAddr)
	return address.IP.String(), address.Port
}

// A server that accepts connections and never answers does not hold the
// wait past its deadline.
func TestWaitHonorsItsDeadlineWithAHangingServer(t *testing.T) {
	release := make(chan struct{})
	host, port := listen(t, func(connection net.Conn) {
		defer connection.Close()
		<-release
	})
	// Registered after listen, so it runs first and lets the handlers end.
	t.Cleanup(func() { close(release) })
	cfg := testdb.Server(t, "postgres")
	cfg.Host, cfg.Port = host, port
	started := time.Now()
	_, err := database.Open(context.Background(), cfg, 1500*time.Millisecond)
	if elapsed := time.Since(started); err == nil || elapsed > 3*time.Second {
		t.Fatalf("waited %v: %v", elapsed, err)
	}
	if err.Error() != "database at "+cfg.Address()+" is unreachable" {
		t.Fatalf("hanging server: %v", err)
	}
}

// A server that is still starting (57P03) or out of connection slots
// (53300) is waited for; the wait connects once the real server answers.
func TestWaitRecoversFromAServerThatIsNotReadyYet(t *testing.T) {
	for _, code := range []string{"57P03", "53300"} {
		t.Run(code, func(t *testing.T) {
			real := testdb.Create(t)
			var refused atomic.Int32
			host, port := listen(t, func(connection net.Conn) {
				defer connection.Close()
				if refused.Add(1) <= 2 {
					backend := pgproto3.NewBackend(connection, connection)
					if _, err := backend.ReceiveStartupMessage(); err != nil {
						return
					}
					backend.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: code, Message: "not ready in this test"})
					backend.Flush()
					return
				}
				upstream, err := net.Dial("tcp", net.JoinHostPort(real.Host, strconv.Itoa(real.Port)))
				if err != nil {
					return
				}
				defer upstream.Close()
				go io.Copy(upstream, connection)
				io.Copy(connection, upstream)
			})
			cfg := real
			cfg.Host, cfg.Port = host, port
			db, err := database.Open(context.Background(), cfg, 20*time.Second)
			if err != nil {
				t.Fatalf("after %d refusals: %v", refused.Load(), err)
			}
			defer db.Close()
			if refused.Load() < 3 {
				t.Fatalf("connected after %d attempts", refused.Load())
			}
			var one int
			if err := db.QueryRow("SELECT 1").Scan(&one); err != nil || one != 1 {
				t.Fatalf("query through the recovered connection: %v", err)
			}
		})
	}
}
