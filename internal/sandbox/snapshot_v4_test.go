package sandbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplyMixedRoundTrip(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	snapshotWriteTree(t, src, map[string]string{"z": "old", "dir/m": "a", "keep": "ok", ".env": "secret", ".lyon-business-tmp/x": "tmp", "dir/.git/x": "private"})
	base := make(map[string]BaselineEntry)
	if err := copySnapshotWithBaseline(t.Context(), src, dst, defaultSnapshotLimits(), base); err != nil {
		t.Fatal(err)
	}
	const a = "ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb"
	if len(base) != 3 || base["dir/m"] != (BaselineEntry{a, 1}) {
		t.Fatalf("baseline: %v", base)
	}
	if err := os.Remove(filepath.Join(dst, "z")); err != nil {
		t.Fatal(err)
	}
	snapshotWriteTree(t, dst, map[string]string{"dir/m": "b", "dir.txt": "\x00\xff"})
	ops, err := buildApplyDiff(t.Context(), dst, base)
	if err != nil {
		t.Fatal(err)
	}
	var frame bytes.Buffer
	if err := writeApplyFrame(&frame, 0, ops, "ok"); err != nil {
		t.Fatal(err)
	}
	// Rust fixture: LE32(0), LE32(len(want)), want, 00 ff 62 02 00 00 00 6f 6b.
	const want = `{"version":4,"ops":[{"op":"create","path":"dir.txt","new_sha256":"06eb7d6a69ee19e5fbdf749018d3d2abfa04bcbd1365db312eb86dc7169389b8","size":2},{"op":"modify","path":"dir/m","base_sha256":"` + a + `","new_sha256":"3e23e8160039594a33894f6564e1b1348bbd7a0088d42c4acb73eeaed59c009d","size":1},{"op":"delete","path":"z","base_sha256":"cba06b5736faf67e54b07b561eae94395e774c517a7d910a54369e1263ccfbd4","size":0}]}`
	read32 := func() uint32 {
		var n uint32
		if err := binary.Read(&frame, binary.LittleEndian, &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if read32() != 0 || read32() != uint32(len(want)) {
		t.Fatal("bad header")
	}
	manifest := frame.Next(len(want))
	if string(manifest) != want {
		t.Fatalf("manifest: %s", manifest)
	}
	var decoded struct{ Ops []applyOp }
	if err := json.Unmarshal(manifest, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, op := range decoded.Ops {
		if op.Op != "delete" && fmt.Sprintf("%x", sha256.Sum256(frame.Next(int(op.Size)))) != op.NewSHA256 {
			t.Fatalf("blob mismatch: %s", op.Path)
		}
	}
	if read32() != 2 || frame.String() != "ok" {
		t.Fatalf("bad output: %x", frame.Bytes())
	}
}

func TestApplyWireVectors(t *testing.T) {
	for _, tc := range []struct {
		code         uint32
		ops          []applyOp
		output, wire string
	}{
		{0, nil, "", "00000000160000007b2276657273696f6e223a342c226f7073223a5b5d7d00000000"},
		{7, []applyOp{{Op: "create", Path: "x", Size: 1, blob: []byte{42}}}, "err", "070000000000000003000000657272"},
	} {
		var buf bytes.Buffer
		if err := writeApplyFrame(&buf, tc.code, tc.ops, tc.output); err != nil || hex.EncodeToString(buf.Bytes()) != tc.wire {
			t.Fatalf("code %d: %x %v", tc.code, buf.Bytes(), err)
		}
	}
	var buf bytes.Buffer
	if err := writeApplyFrame(&buf, 1, nil, strings.Repeat("x", 65537)); err != nil || buf.Len() != 65536+12 || binary.LittleEndian.Uint32(buf.Bytes()[8:]) != 65536 {
		t.Fatalf("output cap: %d, %v", buf.Len(), err)
	}
}

func TestApplyLimits(t *testing.T) {
	for _, tc := range []struct {
		count, size, extra int
		want               string
	}{{64, 0, 0, "64"}, {1, 8 << 20, 8<<20 + 1, "8 MiB"}, {4, 8 << 20, 1, "32 MiB"}} {
		t.Run(tc.want, func(t *testing.T) {
			dst := t.TempDir()
			create := func(name string, size int) {
				f, err := os.Create(filepath.Join(dst, name))
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(f.Truncate(int64(size)), f.Close()); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < tc.count; i++ {
				create(fmt.Sprint(i), tc.size)
			}
			if ops, err := buildApplyDiff(t.Context(), dst, nil); err != nil || len(ops) != tc.count {
				t.Fatalf("boundary: %d %v", len(ops), err)
			}
			create("z", tc.extra)
			if ops, err := buildApplyDiff(t.Context(), dst, nil); err == nil || !strings.Contains(err.Error(), tc.want) || ops != nil {
				t.Fatalf("over limit: %d %v", len(ops), err)
			}
		})
	}
}

func TestApplyRejectUnsafeTree(t *testing.T) {
	for _, tc := range []struct {
		name string
		link func(string, string) error
		want error
	}{{"symlink", os.Symlink, errSnapshotLink}, {"hardlink", os.Link, errSnapshotHardlink}} {
		t.Run(tc.name, func(t *testing.T) {
			dst, other := t.TempDir(), t.TempDir()
			snapshotWriteTree(t, dst, map[string]string{"a": "safe"})
			snapshotWriteTree(t, other, map[string]string{"file": "outside"})
			if err := tc.link(filepath.Join(other, "file"), filepath.Join(dst, "z")); err != nil {
				t.Skip(err)
			}
			if ops, err := buildApplyDiff(t.Context(), dst, nil); !errors.Is(err, tc.want) || ops != nil {
				t.Fatalf("got %v %v", ops, err)
			}
		})
	}
	for _, path := range []string{".env.local", "nested/.git/x", ".lyon-business-tmp/x", "x/secret.PEM", strings.Repeat("a/", 64) + "x"} {
		dst := t.TempDir()
		snapshotWriteTree(t, dst, map[string]string{path: "bad"})
		if ops, err := buildApplyDiff(t.Context(), dst, nil); err == nil || ops != nil {
			t.Fatalf("accepted %q", path)
		}
	}
}

func TestApplyPaths(t *testing.T) {
	for _, path := range []string{"", "/a", "a/", "a//b", ".", "..", "a/../b", "a/./b", `a\b`, "C:/a", "a:b", "a./b", "a /b", "a\x00b", "\x7f", "a\u0085b", "\xff", "con.txt", "prN", "AuX.js", "NUL", "COM1.txt", "com9", "Lpt1.x.y", "LPT9", "nul .txt", "COM¹", ".LyOnEx-Tmp/x", "d/.SSH/id", "a/.ENVrc", "a/credentials.json", strings.Repeat("a/", 64) + "x"} {
		if validApplyPath(path) {
			t.Errorf("accepted %q", path)
		}
	}
	for _, path := range []string{"a/文件.txt", "com10", "LPT0", ".gitignore", strings.Repeat("a/", 63) + "x"} {
		if !validApplyPath(path) {
			t.Errorf("rejected %q", path)
		}
	}
}
