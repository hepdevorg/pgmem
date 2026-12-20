package pgmem_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/shibukawa/pgmem"
)

// benchSnapshot is a snapshot of a server with a small schema, the shape a
// test suite forks from.
func benchSnapshot(b *testing.B) *pgmem.Snapshot {
	b.Helper()
	ctx := context.Background()
	s, err := pgmem.Start(ctx, pgmem.Options{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	conn, err := pgx.Connect(ctx, s.DSN())
	if err != nil {
		b.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE bench(id serial PRIMARY KEY, v text);
		INSERT INTO bench(v) SELECT md5(i::text) FROM generate_series(1, 1000) i`); err != nil {
		b.Fatal(err)
	}
	conn.Close(ctx)
	snap, err := s.Snapshot(ctx, pgmem.SnapshotOptions{MaxForks: 64})
	if err != nil {
		b.Fatal(err)
	}
	return snap
}

// BenchmarkForkLifecycle is one test's database: fork, one connection, one
// query, close.
func BenchmarkForkLifecycle(b *testing.B) {
	snap := benchSnapshot(b)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		srv, err := snap.Fork(ctx)
		if err != nil {
			b.Fatal(err)
		}
		conn, err := pgx.Connect(ctx, srv.DSN())
		if err != nil {
			b.Fatal(err)
		}
		var v string
		if err := conn.QueryRow(ctx, `SELECT v FROM bench WHERE id = $1`, 7).Scan(&v); err != nil {
			b.Fatal(err)
		}
		conn.Close(ctx)
		srv.Close()
	}
}

// BenchmarkConnect is a new session on a running server: the backend's
// start, one query and its exit.
func BenchmarkConnect(b *testing.B) {
	snap := benchSnapshot(b)
	ctx := context.Background()
	srv, err := snap.Fork(ctx)
	if err != nil {
		b.Fatal(err)
	}
	defer srv.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		conn, err := pgx.Connect(ctx, srv.DSN())
		if err != nil {
			b.Fatal(err)
		}
		var v string
		if err := conn.QueryRow(ctx, `SELECT v FROM bench WHERE id = $1`, 7).Scan(&v); err != nil {
			b.Fatal(err)
		}
		conn.Close(ctx)
	}
}
