// Package postgrestest gives integration tests their own database.
package postgrestest

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// URL creates an empty database on the server that
// SWITCHYARD_TEST_DATABASE_URL names, and drops it after the test. It skips the
// test without that variable.
func URL(t *testing.T) string {
	t.Helper()
	server := os.Getenv("SWITCHYARD_TEST_DATABASE_URL")
	if server == "" {
		t.Skip("needs SWITCHYARD_TEST_DATABASE_URL, which make test-integration sets")
	}
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal("SWITCHYARD_TEST_DATABASE_URL is not a URL")
	}
	name := "switchyard_test_" + strings.ToLower(rand.Text())
	admin := func(statement string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	admin("CREATE DATABASE " + name)
	t.Cleanup(func() { admin("DROP DATABASE " + name + " WITH (FORCE)") })
	u.Path = "/" + name
	return u.String()
}
