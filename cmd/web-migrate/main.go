// web-migrate checks or explicitly migrates a dedicated Web PostgreSQL schema.
// It does not load the Web runtime, model configuration or instance identity.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("web-migrate", flag.ContinueOnError)
	// Parse errors can include raw arguments. Use static diagnostics instead.
	flags.SetOutput(io.Discard)
	dsn := flags.String("dsn-file", "", "private PostgreSQL connection file")
	schema := flags.String("schema", "", "existing dedicated application schema")
	corpora := flags.String("corpora-root", "", "corpora root from the Web deployment")
	workspaces := flags.String("workspaces-root", "", "workspaces root from the Web deployment")
	trace := flags.String("trace-root", "", "trace root from the Web deployment")
	apply := flags.Bool("apply", false, "apply embedded migrations; requires an offline Web deployment and backup")
	usage := func(w io.Writer) {
		fmt.Fprintln(w, "Usage: web-migrate -dsn-file FILE -schema NAME -corpora-root DIR -workspaces-root DIR -trace-root DIR [-apply]")
		fmt.Fprintln(w, "Paths must be absolute. Default: check the schema version and checksum without applying migrations.")
	}
	fail := func(message string) int {
		fmt.Fprintln(stderr, "web-migrate: "+message)
		return 1
	}
	if err := flags.Parse(args); err == flag.ErrHelp {
		usage(stdout)
		return 0
	} else if err != nil || flags.NArg() != 0 || *schema == "" {
		usage(stderr)
		return 2
	}
	roots := []string{*corpora, *workspaces, *trace}
	for _, path := range []string{*dsn, *corpora, *workspaces, *trace} {
		if !filepath.IsAbs(path) {
			usage(stderr)
			return 2
		}
	}
	pool, err := storage.OpenPool(ctx, *dsn, roots)
	if err != nil {
		return fail("connection unavailable or private file/root configuration rejected")
	}
	code := func() int {
		db, err := storage.New(pool, *schema, 30*time.Second)
		if err != nil {
			return fail("invalid dedicated schema name")
		}
		if *apply {
			if err := db.Migrate(ctx); err != nil {
				return fail("migration not confirmed; check target, permissions and schema state before retrying")
			}
		}
		if err := db.CheckVersion(ctx); err != nil {
			return fail("schema check failed; verify target, permissions, version and checksum")
		}
		return 0
	}()
	if err := pool.Close(); err != nil && code == 0 {
		return fail("connection close not confirmed; check the target before proceeding")
	}
	if code == 0 {
		fmt.Fprintln(stdout, "Web schema version and checksum match this binary.")
	}
	return code
}
