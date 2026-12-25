// Package testdb gives each PostgreSQL integration test its own synthetic schema.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func URL(t *testing.T) string {
	t.Helper()
	base := os.Getenv("RACE_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("set RACE_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal("invalid RACE_TEST_DATABASE_URL")
	}
	var suffix [8]byte
	rand.Read(suffix[:])
	schema := "fixture_" + hex.EncodeToString(suffix[:])
	conn, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatal("could not connect to PostgreSQL test database")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error("could not remove PostgreSQL fixture schema")
		}
	})
	if _, err := conn.Exec(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create fixture schema: %v", err)
	}
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	return u.String()
}
