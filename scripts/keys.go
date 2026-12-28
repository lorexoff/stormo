//go:build ignore

// Prints the fingerprints of the two keys that sign the releases. It fails until
// both are in the program: scripts/build.sh then makes no release.
package main

import (
	"fmt"
	"os"

	"github.com/lorexoff/stormo/internal/update"
)

func main() {
	keys, err := update.Keys()
	if err != nil {
		fmt.Fprintln(os.Stderr, "keys:", err)
		os.Exit(1)
	}
	for _, k := range keys {
		fmt.Println(k)
	}
}
