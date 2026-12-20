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

	"github.com/shibukawa/pgmem/internal/aot/pgaot"
	"github.com/shibukawa/pgmem/internal/assets"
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
	// maxEntryBytes bounds one file of a saved data directory: PostgreSQL splits
	// relations into 1 GB segments, and WAL segments are smaller.
	maxEntryBytes = 1 << 30
	// maxSnapshotBytes bounds all the files of a saved data directory together;
	// a loaded snapshot lives in memory.
	maxSnapshotBytes = 64 << 30
	// pgmemModule is this module's path, as build info names it.
	pgmemModule = "github.com/shibukawa/pgmem"
)

// savedSnapshot is a saved snapshot's header.
type savedSnapshot struct {
	Format int `json:"format"`
	// Engine identifies the bundled PostgreSQL build (engineID).
	Engine   string   `json:"engine"`
	User     string   `json:"user"`
	Database string   `json:"database"`
	Params   []string `json:"params"`
}

// engineID identifies the PostgreSQL build a data directory belongs to: the
// digest of the generated backend (pgaot.ModuleDigest: its code and data
// segment), the share directory and the initdb image every data directory
// starts from, and of the pgmem build (buildVersion).
var engineID = sync.OnceValues(func() (string, error) {
	info, _ := debug.ReadBuildInfo()

	version, err := buildVersion(info)
	if err != nil {
		return "", err
	}

	return engineDigest(engineArtifacts(), version), nil
})

// engineArtifacts are the embedded artifacts of the PostgreSQL build.
func engineArtifacts() [][]byte {
	return [][]byte{[]byte(pgaot.ModuleDigest), assets.ShareTarGz, pgdata.TarZst}
}

// buildVersion names the pgmem build in info: its module version and checksum
// when it is a released module, else its VCS revision when pgmem is the main
// module, else "" (go test binaries, path replaces), which leaves the
// artifacts to tell builds apart. A main module built from a modified checkout
// cannot name its build, so it neither saves nor loads snapshots.
func buildVersion(info *debug.BuildInfo) (string, error) {
	if info == nil {
		return "", nil
	}

	mod := &info.Main
	for _, dep := range info.Deps {
		if dep.Path == pgmemModule {
			mod = dep
		}
	}

	if mod.Replace != nil {
		mod = mod.Replace
	}

	if mod.Sum != "" {
		return mod.Path + "@" + mod.Version + " " + mod.Sum, nil
	}

	if info.Main.Path != pgmemModule {
		return "", nil
	}

	var revision, modified string

	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value
		}
	}

	if modified == "true" {
		return "", errors.New("pgmem: built from a modified checkout, a snapshot cannot name its build; commit or build with -buildvcs=false")
	}

	if revision == "" {
		return "", nil
	}

	return "vcs " + revision, nil
}

// engineDigest digests artifacts and version, each length-prefixed.
func engineDigest(artifacts [][]byte, version string) string {
	d := sha256.New()

	var n [8]byte

	for _, part := range append(artifacts, []byte(version)) {
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		d.Write(n[:])
		d.Write(part)
	}

	return hex.EncodeToString(d.Sum(nil))
}

// Save writes the snapshot's data directory to w as a tar stream, between a
// header naming the PostgreSQL build and the options it was taken with and a
// trailer carrying a digest of its contents. LoadSnapshot reads it back in
// another process, which then forks it without running the setup that built
// it (migrations, seed data) again. It refuses a data directory holding
// symbolic links: tablespaces live outside it and would not be saved. Save
// works on a copy-on-write view of the snapshot, so Fork waits only while
// that view is taken.
func (sn *Snapshot) Save(w io.Writer) error {
	if sn.closed.Load() {
		return errors.New("pgmem: snapshot is closed")
	}

	build, err := engineID()
	if err != nil {
		return err
	}

	header, err := json.Marshal(savedSnapshot{
		Format: snapshotFormat, Engine: build, User: sn.opts.User, Database: sn.opts.Database,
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
	err = sn.fs.Clone().Walk(engine.PGData, func(p string, st vfs.Stat, data []byte, _ string) error {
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
			return fmt.Errorf("pgmem: cannot save %s: a symbolic link (a tablespace?) leaves the data directory", rel)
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

	build, err := engineID()
	if err != nil {
		return err
	}

	switch {
	case saved.Format != snapshotFormat:
		return fmt.Errorf("pgmem: snapshot format %d, want %d", saved.Format, snapshotFormat)
	case saved.Engine != build:
		return fmt.Errorf("pgmem: snapshot was saved by another PostgreSQL build (%.12s, this is %.12s)",
			saved.Engine, build)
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

	var total int64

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
		case tar.TypeReg:
			// Go's reader expands a PAX sparse entry's holes as it reads, beyond the
			// stream's bytes; Save never writes one.
			for key := range hdr.PAXRecords {
				if strings.HasPrefix(key, "GNU.sparse.") {
					return fmt.Errorf("pgmem: snapshot entry %q is sparse", hdr.Name)
				}
			}

			total += hdr.Size
			if hdr.Size < 0 || hdr.Size > maxEntryBytes || total > maxSnapshotBytes {
				return fmt.Errorf("pgmem: snapshot entry %q is too large (%d bytes)", hdr.Name, hdr.Size)
			}

			// Read as the bytes arrive: a declared size allocates nothing the stream does not hold.
			if data, err = io.ReadAll(tr); err != nil || int64(len(data)) != hdr.Size {
				return fmt.Errorf("pgmem: snapshot is truncated in %s: %w", hdr.Name, errors.Join(err, io.ErrUnexpectedEOF))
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
