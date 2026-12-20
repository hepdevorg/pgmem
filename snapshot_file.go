package pgmem

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/shibukawa/pgmem/internal/engine"
	"github.com/shibukawa/pgmem/internal/pgdata"
	"github.com/shibukawa/pgmem/internal/vfs"
)

// snapshotFormat is the layout Save writes; LoadSnapshot refuses any other.
const snapshotFormat = 1

const (
	// snapshotHeader is the first entry of a saved snapshot: what it needs to load.
	snapshotHeader = ".pgmem-snapshot.json"
	// snapshotTrailer is the last entry: the digest of every entry between, so a
	// stream cut short at an entry boundary, or with altered contents, is refused.
	snapshotTrailer = ".pgmem-snapshot.sha256"
	// maxHeaderBytes bounds the header LoadSnapshot reads.
	maxHeaderBytes = 64 << 10
)

// savedSnapshot is a saved snapshot's header.
type savedSnapshot struct {
	Format int `json:"format"`
	// Engine identifies the bundled PostgreSQL build: the digest of the initdb
	// image every data directory starts from, which changes with the catalog.
	Engine   string   `json:"engine"`
	User     string   `json:"user"`
	Database string   `json:"database"`
	Params   []string `json:"params"`
}

// engineID is the digest of the bundled initdb image.
var engineID = sync.OnceValue(func() string {
	sum := sha256.Sum256(pgdata.TarZst)
	return hex.EncodeToString(sum[:])
})

// Save writes the snapshot's data directory to w as a tar stream, between a
// header naming the PostgreSQL build and the options it was taken with and a
// trailer carrying a digest of its contents. LoadSnapshot reads it back in
// another process, which then forks it without running the setup that built
// it (migrations, seed data) again.
func (sn *Snapshot) Save(w io.Writer) error {
	if sn.closed.Load() {
		return errors.New("pgmem: snapshot is closed")
	}

	header, err := json.Marshal(savedSnapshot{
		Format: snapshotFormat, Engine: engineID(), User: sn.opts.User, Database: sn.opts.Database,
		Params: sn.opts.Params,
	})
	if err != nil {
		return err
	}

	tw := tar.NewWriter(w)
	if err = writeEntry(tw, &tar.Header{Name: snapshotHeader, Typeflag: tar.TypeReg, Mode: 0o600}, header); err != nil {
		return err
	}

	digest := sha256.New()
	err = sn.fs.Walk(engine.PGData, func(p string, st vfs.Stat, data []byte, target string) error {
		rel := strings.TrimPrefix(strings.TrimPrefix(p, engine.PGData), "/")
		if rel == "" {
			return nil
		}

		hdr := &tar.Header{Name: rel, Mode: int64(st.Mode & 0o777), ModTime: st.Mtime}

		switch st.Mode & vfs.S_IFMT {
		case vfs.S_IFDIR:
			hdr.Typeflag = tar.TypeDir
			data = nil
		case vfs.S_IFLNK:
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, target
			data = nil
		case vfs.S_IFREG:
			hdr.Typeflag = tar.TypeReg
		default:
			// Sockets and pipes belong to a running server, never to a snapshot's data.
			return nil
		}

		digestEntry(digest, hdr, data)

		return writeEntry(tw, hdr, data)
	})
	if err != nil {
		return err
	}

	sum := hex.EncodeToString(digest.Sum(nil))
	if err = writeEntry(tw, &tar.Header{Name: snapshotTrailer, Typeflag: tar.TypeReg, Mode: 0o600}, []byte(sum)); err != nil {
		return err
	}

	return tw.Close()
}

// LoadSnapshot reads a snapshot Save wrote, for servers with opts. It refuses
// a stream saved by another PostgreSQL build or format, or with other user,
// database or params than opts (after pgmem's defaults), and a stream that is
// truncated or whose contents do not match its digest. Forks of the result
// behave as forks of the snapshot that was saved.
func LoadSnapshot(ctx context.Context, r io.Reader, opts Options, sopts SnapshotOptions) (*Snapshot, error) {
	opts = opts.withDefaults()

	tr := tar.NewReader(r)
	if err := readHeader(tr, opts); err != nil {
		return nil, err
	}

	e, err := sharedEngine()
	if err != nil {
		return nil, err
	}

	fs, err := e.BaseFS()
	if err != nil {
		return nil, err
	}

	if err = readData(ctx, tr, fs); err != nil {
		return nil, err
	}

	// Decoding leaves tar buffers as garbage; give them back as Start does.
	debug.FreeOSMemory()

	if sopts.MaxForks <= 0 {
		sopts.MaxForks = defaultMaxForks(opts.Params, memoryLimit(), runtime.GOMAXPROCS(0))
	}

	opts.Port = 0

	return &Snapshot{e: e, opts: opts, fs: fs, slots: make(chan struct{}, sopts.MaxForks)}, nil
}

func readHeader(tr *tar.Reader, opts Options) error {
	hdr, err := tr.Next()
	if err != nil {
		return fmt.Errorf("pgmem: not a saved snapshot: %w", err)
	}

	if hdr.Name != snapshotHeader || hdr.Typeflag != tar.TypeReg || hdr.Size > maxHeaderBytes {
		return fmt.Errorf("pgmem: not a saved snapshot: first entry is %q", hdr.Name)
	}

	raw, err := io.ReadAll(tr)
	if err != nil {
		return fmt.Errorf("pgmem: read snapshot header: %w", err)
	}

	var saved savedSnapshot
	if err = json.Unmarshal(raw, &saved); err != nil {
		return fmt.Errorf("pgmem: read snapshot header: %w", err)
	}

	switch {
	case saved.Format != snapshotFormat:
		return fmt.Errorf("pgmem: snapshot format %d, want %d", saved.Format, snapshotFormat)
	case saved.Engine != engineID():
		return fmt.Errorf("pgmem: snapshot was saved by another PostgreSQL build (%.12s, this is %.12s)",
			saved.Engine, engineID())
	case saved.User != opts.User || saved.Database != opts.Database:
		return fmt.Errorf("pgmem: snapshot is of user %q, database %q, not %q, %q",
			saved.User, saved.Database, opts.User, opts.Database)
	case !slices.Equal(saved.Params, opts.Params):
		return fmt.Errorf("pgmem: snapshot was taken with params %q, not %q", saved.Params, opts.Params)
	}

	return nil
}

// readData unpacks the data directory into fs and checks the trailer's digest.
func readData(ctx context.Context, tr *tar.Reader, fs *vfs.FS) error {
	if _, errno := fs.MkdirAll(engine.PGData, 0o700); errno != vfs.OK {
		return errno
	}

	digest := sha256.New()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("pgmem: snapshot is truncated: no trailer")
		}

		if err != nil {
			return fmt.Errorf("pgmem: read snapshot: %w", err)
		}

		if hdr.Name == snapshotTrailer {
			return checkTrailer(tr, digest)
		}

		if strings.HasPrefix(hdr.Name, "/") || slices.Contains(strings.Split(hdr.Name, "/"), "..") {
			return fmt.Errorf("pgmem: snapshot entry %q leaves the data directory", hdr.Name)
		}

		p := engine.PGData + "/" + strings.TrimSuffix(hdr.Name, "/")

		var data []byte

		switch hdr.Typeflag {
		case tar.TypeDir:
			if _, errno := fs.MkdirAll(p, uint32(hdr.Mode)); errno != vfs.OK {
				return fmt.Errorf("pgmem: mkdir %s: %w", p, errno)
			}
		case tar.TypeSymlink:
			if errno := fs.Symlink(hdr.Linkname, p); errno != vfs.OK {
				return fmt.Errorf("pgmem: symlink %s: %w", p, errno)
			}
		case tar.TypeReg:
			data = make([]byte, hdr.Size)
			if _, err = io.ReadFull(tr, data); err != nil {
				return fmt.Errorf("pgmem: snapshot is truncated in %s: %w", hdr.Name, err)
			}

			if errno := fs.PutFile(p, data, uint32(hdr.Mode)); errno != vfs.OK {
				return fmt.Errorf("pgmem: write %s: %w", p, errno)
			}
		default:
			return fmt.Errorf("pgmem: snapshot entry %q has type %q", hdr.Name, hdr.Typeflag)
		}

		digestEntry(digest, hdr, data)
	}
}

func checkTrailer(tr *tar.Reader, digest hash.Hash) error {
	want, err := io.ReadAll(io.LimitReader(tr, 128))
	if err != nil {
		return fmt.Errorf("pgmem: read snapshot trailer: %w", err)
	}

	if got := hex.EncodeToString(digest.Sum(nil)); !bytes.Equal(want, []byte(got)) {
		return errors.New("pgmem: snapshot contents do not match their digest")
	}

	if _, err = tr.Next(); !errors.Is(err, io.EOF) {
		return errors.New("pgmem: snapshot has entries after its trailer")
	}

	return nil
}

// digestEntry adds one entry's type, name, mode, link target and contents to d.
func digestEntry(d hash.Hash, hdr *tar.Header, data []byte) {
	var n [8]byte

	name := strings.TrimSuffix(hdr.Name, "/")

	d.Write([]byte{hdr.Typeflag})
	binary.BigEndian.PutUint64(n[:], uint64(len(name)))
	d.Write(n[:])
	d.Write([]byte(name))
	binary.BigEndian.PutUint64(n[:], uint64(hdr.Mode))
	d.Write(n[:])
	binary.BigEndian.PutUint64(n[:], uint64(len(hdr.Linkname)))
	d.Write(n[:])
	d.Write([]byte(hdr.Linkname))
	binary.BigEndian.PutUint64(n[:], uint64(len(data)))
	d.Write(n[:])
	d.Write(data)
}

func writeEntry(tw *tar.Writer, hdr *tar.Header, data []byte) error {
	hdr.Size = int64(len(data))
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}

	_, err := tw.Write(data)

	return err
}
