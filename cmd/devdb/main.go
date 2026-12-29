// Command devdb runs a local PostgreSQL 18 instance for development without
// Docker. It is intended for contributors on machines where Docker Desktop is
// unavailable; production deployments should use a managed PostgreSQL or the
// docker-compose stack instead.
//
// Usage:
//
//	go run ./cmd/devdb            # listens on 127.0.0.1:5432, data in the user cache dir
//	go run ./cmd/devdb -port 55432
//	go run ./cmd/devdb -data ./.devdb -verbose
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

const (
	devUser     = "freetoken"
	devPassword = "freetoken_local_dev"
	devDatabase = "freetoken"
)

func main() {
	port := flag.Uint("port", 5432, "TCP port to listen on (loopback only)")
	dataDir := flag.String("data", "", "base directory for data/binaries (default: <user cache>/freetoken/devdb)")
	verbose := flag.Bool("verbose", false, "print PostgreSQL server logs")
	flag.Parse()

	if *port < 1 || *port > 65535 {
		fatalf("invalid -port %d", *port)
	}

	base := *dataDir
	if base == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			fatalf("resolve user cache dir: %v", err)
		}
		base = filepath.Join(cache, "freetoken", "devdb")
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		fatalf("resolve data dir: %v", err)
	}

	var pgLog io.Writer = io.Discard
	if *verbose {
		pgLog = os.Stdout
	}

	cfg := embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V18).
		Username(devUser).
		Password(devPassword).
		Database(devDatabase).
		Port(uint32(*port)).
		Locale("C").
		BinariesPath(filepath.Join(absBase, "bin")).
		RuntimePath(filepath.Join(absBase, "run")).
		DataPath(filepath.Join(absBase, "data")).
		StartTimeout(180 * time.Second).
		Logger(pgLog)

	fmt.Printf("starting dev postgres (first run extracts binaries, this can take ~30s)...\n  data dir: %s\n", absBase)
	db := embeddedpostgres.NewDatabase(cfg)
	if err := db.Start(); err != nil {
		fatalf("start postgres: %v", err)
	}

	dsn := fmt.Sprintf("postgres://%s:%s@127.0.0.1:%d/%s?sslmode=disable", devUser, devPassword, *port, devDatabase)
	fmt.Printf(`
dev postgres is ready (PostgreSQL 18, loopback only)

  DSN: %s

Run the gateway in another terminal:

  export FREETOKEN_ENV=development
  export FREETOKEN_COOKIE_SECURE=false
  export FREETOKEN_DATABASE_URL='%s'
  export FREETOKEN_MASTER_KEY="$(go run ./cmd/freetoken genkey)"
  go run ./cmd/freetoken serve

Then open the console at http://127.0.0.1:8081

Press Ctrl+C to stop postgres.
`, dsn, dsn)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	fmt.Println("\nstopping dev postgres...")
	if err := db.Stop(); err != nil && !errors.Is(err, embeddedpostgres.ErrServerNotStarted) {
		log.Printf("stop postgres: %v", err)
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "devdb: "+format+"\n", args...)
	os.Exit(1)
}
