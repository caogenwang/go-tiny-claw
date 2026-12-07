package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Synthetic malformed connection contents ensure even the allowed path never
// reaches a database. An overlap must be rejected BEFORE parsing these bytes,
// not merely return the same non-nil error as a failed parse or connection.
func TestCredentialsRejectReadableParentAliasesBeforeParsing(t *testing.T) {
	const malformed = "postgres://["
	const overlap = "PostgreSQL credentials overlap agent-readable storage"
	for _, kind := range []string{"corpora", "workspaces", "traces"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			readable := filepath.Join(base, kind)
			nested := filepath.Join(readable, "nested", "deeper")
			if err := os.MkdirAll(nested, 0700); err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(nested, "synthetic-connection")
			if err := os.WriteFile(name, []byte(malformed), 0600); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(base, "nested-alias")
			if err := os.Symlink(nested, alias); err != nil {
				t.Fatal(err)
			}
			rootAlias := filepath.Join(base, "readable-root-alias")
			if err := os.Symlink(readable, rootAlias); err != nil {
				t.Fatal(err)
			}
			for _, check := range []struct {
				label, file, root string
			}{
				{"direct", name, readable},
				{"nested_alias", filepath.Join(alias, filepath.Base(name)), readable},
				{"root_alias", filepath.Join(alias, filepath.Base(name)), rootAlias},
			} {
				t.Run(check.label, func(t *testing.T) {
					pool, err := OpenPool(context.Background(), check.file, []string{check.root})
					if pool != nil {
						pool.Close()
						t.Fatal("readable connection file reached a pool")
					}
					if err == nil || err.Error() != overlap {
						t.Fatal("readable connection file was not rejected before parsing")
					}
				})
			}
			if _, err := os.Stat(name); err != nil {
				t.Fatal("synthetic connection evidence was removed")
			}
			// A parent alias outside readable storage remains supported. Requiring
			// the safe parse error rules out a blanket rejection of all aliases.
			private := filepath.Join(base, "private")
			if err := os.Mkdir(private, 0700); err != nil {
				t.Fatal(err)
			}
			privateName := filepath.Join(private, "synthetic-connection")
			if err := os.WriteFile(privateName, []byte(malformed), 0600); err != nil {
				t.Fatal(err)
			}
			privateAlias := filepath.Join(base, "private-alias")
			if err := os.Symlink(private, privateAlias); err != nil {
				t.Fatal(err)
			}
			pool, err := OpenPool(context.Background(), filepath.Join(privateAlias, filepath.Base(privateName)), []string{readable})
			if pool != nil {
				pool.Close()
				t.Fatal("malformed synthetic connection reached a pool")
			}
			if err == nil || err.Error() != "invalid PostgreSQL connection configuration" {
				t.Fatal("private connection alias was rejected or exposed an unsafe error")
			}
		})
	}
}
