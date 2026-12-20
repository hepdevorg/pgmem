package pgmem_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shibukawa/pgmem"
)

func liveHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// A fork's memory, its data directory and its processes' linear memory, is
// garbage once the fork is closed and its clients have hung up. A test suite
// that forks per test must not hold every fork it ever closed.
func TestClosedForksReleaseTheirMemory(t *testing.T) {
	requireForksReleased(t, true)
}

// A client a test has not closed yet when its fork closes (a pool torn down
// after the database, a goroutine still holding a connection) gets its 57P01
// later; meanwhile its socket must not keep the closed fork's data alive.
func TestClosedForksReleaseTheirMemoryWhileClientsLinger(t *testing.T) {
	requireForksReleased(t, false)
}

func requireForksReleased(t *testing.T, hangUp bool) {
	t.Helper()
	ctx := context.Background()
	s := startServer(t, pgmem.Options{})
	snap, err := s.Snapshot(ctx, pgmem.SnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { snap.Close() })

	var lingering []*pgx.Conn
	t.Cleanup(func() {
		for _, c := range lingering {
			c.Close(ctx)
		}
	})
	write := func(f *pgmem.Server) {
		c, err := pgx.Connect(ctx, f.DSN())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(ctx, `CREATE TABLE pad AS SELECT g, repeat('x', 200) AS v FROM generate_series(1, 20000) g`); err != nil {
			t.Fatal(err)
		}
		if hangUp {
			c.Close(ctx)
		} else {
			lingering = append(lingering, c)
		}
	}

	// One fork first, so the baseline holds everything a fork leaves behind
	// for good (the shared engine, pools).
	first, err := snap.Fork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	write(first)
	first.Close()
	baseline := liveHeap()

	const forks = 10
	for range forks {
		f, err := snap.Fork(ctx)
		if err != nil {
			t.Fatal(err)
		}
		write(f)
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// Closing is asynchronous for the processes' goroutines; allow them a
	// moment, far below any linger of client sockets.
	deadline := time.Now().Add(3 * time.Second)
	var live uint64
	for {
		live = liveHeap()
		if live < baseline+64<<20 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if live >= baseline+64<<20 {
		t.Fatalf("%d closed forks still hold %d MB of heap beyond the baseline of %d MB",
			forks, (live-baseline)>>20, baseline>>20)
	}
}
