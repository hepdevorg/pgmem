package pgmem_test

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shibukawa/pgmem"
)

// state is what a fork shows of the schema a test built: catalog, rows,
// sequences, roles and row-level security, as one comparable text.
func state(t *testing.T, dsn string) string {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)

	var b strings.Builder
	for _, q := range []string{
		`SELECT string_agg(relname||':'||relkind::text||':'||relrowsecurity||':'||relforcerowsecurity, ',' ORDER BY relname)
		 FROM pg_class WHERE relnamespace='public'::regnamespace`,
		`SELECT string_agg(polname||':'||pg_get_expr(polqual, polrelid), ',' ORDER BY polname) FROM pg_policy`,
		`SELECT string_agg(rolname||':'||rolcanlogin||':'||rolbypassrls, ',' ORDER BY rolname)
		 FROM pg_roles WHERE rolname LIKE 'app_%'`,
		`SELECT string_agg(id||':'||tenant||':'||note, ',' ORDER BY id) FROM items`,
		`SELECT last_value||':'||is_called FROM items_id_seq`,
	} {
		var v *string
		if err := c.QueryRow(ctx, q).Scan(&v); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if v != nil {
			b.WriteString(*v)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// seeded starts a server and builds a schema with a sequence, a role, rows
// and forced row-level security, then snapshots it.
func seeded(t *testing.T, opts pgmem.Options) *pgmem.Snapshot {
	t.Helper()
	s := startServer(t, opts)
	ctx := context.Background()
	c, err := pgx.Connect(ctx, s.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	for _, q := range []string{
		`CREATE ROLE app_reader LOGIN PASSWORD 'p' NOBYPASSRLS`,
		`CREATE TABLE items(id bigserial PRIMARY KEY, tenant int NOT NULL, note text NOT NULL)`,
		`ALTER TABLE items ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE items FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_rows ON items USING (tenant = current_setting('app.tenant')::int)`,
		`GRANT SELECT ON items TO app_reader`,
		`INSERT INTO items(tenant, note) VALUES (1, 'a'), (1, 'b'), (2, 'c')`,
	} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	snap, err := s.Snapshot(ctx, pgmem.SnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { snap.Close() })
	return snap
}

func fork(t *testing.T, snap *pgmem.Snapshot) *pgmem.Server {
	t.Helper()
	f, err := snap.Fork(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func save(t *testing.T, snap *pgmem.Snapshot) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := snap.Save(&b); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A loaded snapshot forks the same database as the snapshot that was saved:
// catalog, rows, sequences, roles and row-level security, which still applies.
func TestSnapshotSaveLoad(t *testing.T) {
	opts := pgmem.Options{Database: "app", User: "tester"}
	live := seeded(t, opts)
	saved := save(t, live)
	t.Logf("saved %d bytes", len(saved))

	start := time.Now()
	loaded, err := pgmem.LoadSnapshot(context.Background(), bytes.NewReader(saved), opts, pgmem.SnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("loaded in %s", time.Since(start))
	defer loaded.Close()

	a, b := fork(t, live), fork(t, loaded)
	if got, want := state(t, b.DSN()), state(t, a.DSN()); got != want {
		t.Fatalf("loaded fork shows\n%s\nlive fork shows\n%s", got, want)
	}

	// The sequence continues where it was, and the policy filters as before.
	ctx := context.Background()
	c, err := pgx.Connect(ctx, strings.Replace(b.DSN(), "tester@", "app_reader:p@", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `SET app.tenant = '1'`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := c.QueryRow(ctx, `SELECT count(*) FROM items`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("app_reader sees %d rows of tenant 1 (%v), want 2", n, err)
	}
	owner, err := pgx.Connect(ctx, b.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close(ctx)
	if _, err := owner.Exec(ctx, `SET app.tenant = '1'`); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := owner.QueryRow(ctx, `INSERT INTO items(tenant, note) VALUES (1, 'd') RETURNING id`).
		Scan(&id); err != nil || id != 4 {
		t.Fatalf("next id %d (%v), want 4", id, err)
	}
}

// LoadSnapshot refuses a stream of other options or another format, and one
// that is truncated, altered or not a saved snapshot at all.
func TestLoadSnapshotRefuses(t *testing.T) {
	opts := pgmem.Options{Database: "app", User: "tester"}
	saved := save(t, seeded(t, opts))
	load := func(b []byte, o pgmem.Options) error {
		snap, err := pgmem.LoadSnapshot(context.Background(), bytes.NewReader(b), o, pgmem.SnapshotOptions{})
		if err == nil {
			snap.Close()
		}
		return err
	}

	if err := load(saved, opts); err != nil {
		t.Fatalf("the saved stream itself: %v", err)
	}

	for _, c := range []struct {
		name string
		data []byte
		opts pgmem.Options
		want string
	}{
		{"other database", saved, pgmem.Options{Database: "other", User: "tester"}, "database"},
		{"other params", saved, pgmem.Options{Database: "app", User: "tester", Params: []string{"-c", "work_mem=8MB"}}, "params"},
		{"other format", rewriteHeader(t, saved, `"format":1`, `"format":2`), opts, "format"},
		{"other build", rewriteHeader(t, saved, `"engine":"`, `"engine":"0`), opts, "another PostgreSQL build"},
		{"truncated mid-entry", saved[:len(saved)/2], opts, "truncated"},
		{"truncated at an entry", dropTrailer(t, saved), opts, "truncated"},
		{"altered contents", flipLastFileByte(t, saved), opts, "digest"},
		{"not a snapshot", []byte("hello"), opts, "not a saved snapshot"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := load(c.data, c.opts)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("LoadSnapshot = %v, want an error naming %q", err, c.want)
			}
		})
	}
}

// LoadSnapshot refuses hostile entries after a valid header without writing
// outside the data directory, allocating what the stream does not hold or
// waiting for bytes that never come.
func TestLoadSnapshotRefusesHostileEntries(t *testing.T) {
	opts := pgmem.Options{Database: "app", User: "tester"}
	saved := save(t, seeded(t, opts))
	// The first load starts the shared engine, so the cases measure only themselves.
	warm, err := pgmem.LoadSnapshot(context.Background(), bytes.NewReader(saved), opts, pgmem.SnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	warm.Close()

	hdrs, data := entries(t, saved)
	header := rewrite(t, hdrs[:1], data[:1])
	header = header[:len(header)-1024] // no end-of-archive blocks
	entry := func(h *tar.Header, body []byte) []byte {
		var b bytes.Buffer
		b.Write(header)
		tw := tar.NewWriter(&b)
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if body != nil {
			if _, err := tw.Write(body); err != nil {
				t.Fatal(err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
		} else if err := tw.Flush(); err != nil && !strings.Contains(err.Error(), "missed writing") {
			t.Fatal(err)
		}
		return b.Bytes()
	}

	for _, c := range []struct {
		name string
		data []byte
		want string
	}{
		{"traversal", entry(&tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}, []byte("x")), "leaves the data directory"},
		{"absolute", entry(&tar.Header{Name: "/etc/escape", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}, []byte("x")), "leaves the data directory"},
		{"symlink", entry(&tar.Header{Name: "base/link", Typeflag: tar.TypeSymlink, Linkname: "/tmp", Mode: 0o777}, []byte{}), "has type"},
		{"oversize", entry(&tar.Header{Name: "base/huge", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1 << 40}, nil), "too large"},
		{"declared beyond the stream", entry(&tar.Header{Name: "base/short", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1 << 30}, nil), "truncated"},
		{"sparse", append(append(slices.Clone(header), sparseEntry("base/sparse", 1<<30)...), make([]byte, 1024)...), "sparse"},
		{"truncated header", saved[:300], "not a saved snapshot"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			done := make(chan error, 1)
			go func() {
				snap, err := pgmem.LoadSnapshot(context.Background(), bytes.NewReader(c.data), opts, pgmem.SnapshotOptions{})
				if err == nil {
					snap.Close()
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("LoadSnapshot = %v, want an error naming %q", err, c.want)
				}
				// Refusing allocates about what the stream holds, not what it declares.
				runtime.ReadMemStats(&after)
				if grew := after.TotalAlloc - before.TotalAlloc; grew > 256<<20 {
					t.Fatalf("LoadSnapshot allocated %d MB refusing a %d KB stream", grew>>20, len(c.data)>>10)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("LoadSnapshot still runs after 30 s")
			}
		})
	}
}

// sparseEntry is a PAX 1.0 sparse file of size bytes, all hole: a few hundred
// bytes that Go's tar reader expands to size zeros. tar.Writer drops GNU.sparse
// records, so the blocks are written by hand.
func sparseEntry(name string, size int64) []byte {
	var records strings.Builder
	for _, kv := range [][2]string{
		{"GNU.sparse.major", "1"}, {"GNU.sparse.minor", "0"}, {"GNU.sparse.name", name},
		{"GNU.sparse.realsize", strconv.FormatInt(size, 10)},
	} {
		rec := " " + kv[0] + "=" + kv[1] + "\n"
		n := len(rec) + 1
		for len(strconv.Itoa(n))+len(rec) != n {
			n++
		}
		records.WriteString(strconv.Itoa(n) + rec)
	}
	sparseMap := "1\n" + strconv.FormatInt(size, 10) + "\n0\n" // one empty region at the end
	return append(rawEntry(tar.TypeXHeader, "PaxHeaders/"+name, []byte(records.String())),
		rawEntry(tar.TypeReg, name, append([]byte(sparseMap), make([]byte, 512-len(sparseMap))...))...)
}

// rawEntry is one ustar header block for name and its padded body.
func rawEntry(typeflag byte, name string, body []byte) []byte {
	b := make([]byte, 512, 512+(len(body)+511)/512*512)
	copy(b[0:100], name)
	copy(b[100:], "0000644\x00")
	copy(b[108:], "0000000\x00")
	copy(b[116:], "0000000\x00")
	copy(b[124:], fmt.Sprintf("%011o\x00", len(body)))
	copy(b[136:], "00000000000\x00")
	copy(b[148:], "        ")
	b[156] = typeflag
	copy(b[257:], "ustar\x0000")
	sum := 0
	for _, c := range b {
		sum += int(c)
	}
	copy(b[148:], fmt.Sprintf("%06o\x00 ", sum))
	b = append(b, body...)
	return append(b, make([]byte, cap(b)-len(b))...)
}

// Save refuses a snapshot whose data lives partly in a tablespace outside the
// data directory, which it could not bring back.
func TestSnapshotSaveRefusesTablespaces(t *testing.T) {
	s := startServer(t, pgmem.Options{Database: "app", User: "tester"})
	ctx := context.Background()
	c, err := pgx.Connect(ctx, s.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	for _, q := range []string{
		`CREATE TABLESPACE outside LOCATION '/tmp'`,
		`CREATE TABLE spaced(id int) TABLESPACE outside`,
		`INSERT INTO spaced VALUES (1), (2)`,
	} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	snap, err := s.Snapshot(ctx, pgmem.SnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()

	if err := snap.Save(io.Discard); err == nil || !strings.Contains(err.Error(), "tablespace") {
		t.Fatalf("Save = %v, want a refusal naming the tablespace", err)
	}
}

// entries reads every entry of a tar stream.
func entries(t *testing.T, b []byte) ([]*tar.Header, [][]byte) {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(b))
	var hdrs []*tar.Header
	var data [][]byte
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return hdrs, data
		}
		if err != nil {
			t.Fatal(err)
		}
		d, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		hdrs, data = append(hdrs, h), append(data, d)
	}
}

func rewrite(t *testing.T, hdrs []*tar.Header, data [][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for i, h := range hdrs {
		h.Size = int64(len(data[i]))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func rewriteHeader(t *testing.T, b []byte, old, new string) []byte {
	t.Helper()
	hdrs, data := entries(t, b)
	if !bytes.Contains(data[0], []byte(old)) {
		t.Fatalf("header %s has no %s", data[0], old)
	}
	data[0] = bytes.Replace(data[0], []byte(old), []byte(new), 1)
	return rewrite(t, hdrs, data)
}

func dropTrailer(t *testing.T, b []byte) []byte {
	t.Helper()
	hdrs, data := entries(t, b)
	return rewrite(t, hdrs[:len(hdrs)-1], data[:len(data)-1])
}

func flipLastFileByte(t *testing.T, b []byte) []byte {
	t.Helper()
	hdrs, data := entries(t, b)
	for i := len(hdrs) - 2; i > 0; i-- {
		if hdrs[i].Typeflag == tar.TypeReg && len(data[i]) > 0 {
			data[i][len(data[i])-1] ^= 0xff
			return rewrite(t, hdrs, data)
		}
	}
	t.Fatal("no file to alter")
	return nil
}
