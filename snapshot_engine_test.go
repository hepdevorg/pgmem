package pgmem

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/shibukawa/pgmem/internal/aot/pgaot"
	"github.com/shibukawa/pgmem/internal/assets"
	"github.com/shibukawa/pgmem/internal/pgdata"
)

// A saved snapshot names the build it came from: the generated backend (code
// and data segment, pgaot.ModuleDigest), the share directory, the initdb image
// and the pgmem build all go into engineID, so LoadSnapshot refuses a stream
// another build saved.
func TestEngineIDCoversEveryArtifact(t *testing.T) {
	info, _ := debug.ReadBuildInfo()
	version, err := buildVersion(info)
	if err != nil {
		t.Fatal(err)
	}

	id, err := engineID()
	if err != nil {
		t.Fatal(err)
	}

	artifacts := [][]byte{[]byte(pgaot.ModuleDigest), assets.ShareTarGz, pgdata.TarZst}
	if got := engineDigest(artifacts, version); got != id {
		t.Fatalf("engineID = %s, want the digest of the backend module, share directory and initdb image, %s", id, got)
	}

	for i, artifact := range artifacts {
		changed := slices.Clone(artifacts)
		changed[i] = bytes.Clone(artifact)
		changed[i][len(artifact)/2] ^= 0xff

		if engineDigest(changed, version) == id {
			t.Errorf("changing artifact %d leaves engineID as it was", i)
		}
	}

	if engineDigest(artifacts, version+"+changed") == id {
		t.Error("changing the pgmem build leaves engineID as it was")
	}
}

// ModuleDigest is the digest wasm/aot-digest.sh computes over the generated
// backend as it is checked in: regenerating the backend without it fails here.
func TestModuleDigestIsCurrent(t *testing.T) {
	dir := filepath.Join("internal", "aot", "pgaot")

	var files []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() != "module_digest.go" &&
			(strings.HasSuffix(d.Name(), ".go") || d.Name() == "data.bin") {
			files = append(files, "./"+filepath.ToSlash(strings.TrimPrefix(p, dir+string(filepath.Separator))))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)

	var list strings.Builder
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&list, "%x  %s\n", sha256.Sum256(data), f)
	}
	sum := sha256.Sum256([]byte(list.String()))
	if got := hex.EncodeToString(sum[:]); got != pgaot.ModuleDigest {
		t.Fatalf("pgaot.ModuleDigest = %s, the generated backend digests to %s: run wasm/aot-digest.sh", pgaot.ModuleDigest, got)
	}
}

// A released pgmem names itself by module version and sum, a pgmem checkout by
// its revision; a modified checkout cannot name its build and is refused.
func TestBuildVersion(t *testing.T) {
	main := func(sum string, settings ...string) *debug.BuildInfo {
		info := &debug.BuildInfo{Main: debug.Module{Path: pgmemModule, Version: "(devel)", Sum: sum}}
		for i := 0; i < len(settings); i += 2 {
			info.Settings = append(info.Settings, debug.BuildSetting{Key: settings[i], Value: settings[i+1]})
		}
		return info
	}
	released := &debug.BuildInfo{
		Main: debug.Module{Path: "example.com/app"},
		Deps: []*debug.Module{{Path: pgmemModule, Version: "v1.2.3", Sum: "h1:abc"}},
	}

	for _, c := range []struct {
		name string
		info *debug.BuildInfo
		want string
		err  bool
	}{
		{"released dependency", released, pgmemModule + "@v1.2.3 h1:abc", false},
		{"clean checkout", main("", "vcs.revision", "abc123", "vcs.modified", "false"), "vcs abc123", false},
		{"other revision", main("", "vcs.revision", "def456", "vcs.modified", "false"), "vcs def456", false},
		{"modified checkout", main("", "vcs.revision", "abc123", "vcs.modified", "true"), "", true},
		{"no VCS stamp", main(""), "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := buildVersion(c.info)
			if got != c.want || (err != nil) != c.err {
				t.Fatalf("buildVersion = %q, %v; want %q, error %v", got, err, c.want, c.err)
			}
		})
	}
}
