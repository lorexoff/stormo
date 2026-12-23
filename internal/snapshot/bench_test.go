package snapshot

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// benchFiles is a project of ordinary size: 6,400 files in 640 folders, most of
// them small, 16 of 2 MB.
const benchFiles = 6400

func benchRepo(b *testing.B) string {
	b.Helper()
	b.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	b.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	dir := b.TempDir()
	r := rand.New(rand.NewPCG(1, 2))
	for i := range benchFiles {
		size := 500 + r.IntN(12_000)
		if i%400 == 0 {
			size = 2 << 20
		}
		p := filepath.Join(dir, fmt.Sprintf("apps/a%d/src/m%d/f%d.ts", i%8, i%640, i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, bytes.Repeat([]byte{byte(i), byte(i >> 8), '\n', 'x'}, size/4), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	run(b, dir, "git", "init", "-q")
	run(b, dir, "git", "add", "-A")
	return dir
}

func benchBuild(b *testing.B, dir string, o Options) {
	b.Helper()
	m, err := Build(dir, o)
	if err != nil || len(m.Entries) != benchFiles {
		b.Fatalf("%d entries, %v", len(m.Entries), err)
	}
}

func BenchmarkBuild(b *testing.B) {
	dir := benchRepo(b)
	index := filepath.Join(b.TempDir(), "index")
	time.Sleep(settleTime + 100*time.Millisecond) // the files are too new to be trusted
	b.Run("unchanged", func(b *testing.B) {
		benchBuild(b, dir, Options{Index: index})
		for b.Loop() {
			benchBuild(b, dir, Options{Index: index})
		}
	})
	b.Run("empty index", func(b *testing.B) {
		for b.Loop() {
			_ = os.Remove(index)
			benchBuild(b, dir, Options{Index: index})
		}
	})
	b.Run("one file changed", func(b *testing.B) {
		benchBuild(b, dir, Options{Index: index})
		for i := 0; b.Loop(); i++ {
			if err := os.WriteFile(filepath.Join(dir, "apps/a1/src/m1/f1.ts"), fmt.Append(nil, i), 0o644); err != nil {
				b.Fatal(err)
			}
			benchBuild(b, dir, Options{Index: index})
		}
	})
}
