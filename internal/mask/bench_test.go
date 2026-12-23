package mask

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"testing"
)

// BenchmarkWriter masks 8 MB of a log in blocks of 32 KB, with one token and with
// what a machine that is coordinator, client and node has to hide.
func BenchmarkWriter(b *testing.B) {
	random := func(n int) []byte {
		p := make([]byte, n)
		_, _ = rand.Read(p)
		return p
	}
	var words []string
	for range 7 {
		words = append(words, hex.EncodeToString(random(32)))
	}
	for range 3 {
		words = append(words, base64.StdEncoding.EncodeToString(random(48)))
	}
	line := "2026-12-23 10:00:00 ok 1234 src/components/Table.test.tsx > sorts the rows by name (12 ms)\n"
	block := []byte(strings.Repeat(line, 32<<10/len(line)))
	for _, n := range []int{1, len(words)} {
		values := Forms(words[:n])
		b.Run(fmt.Sprintf("%d_values", len(values)), func(b *testing.B) {
			b.SetBytes(256 * int64(len(block)))
			for b.Loop() {
				w := Writer(io.Discard, values)
				for range 256 {
					_, _ = w.Write(block)
				}
				_ = w.Close()
			}
		})
	}
}
