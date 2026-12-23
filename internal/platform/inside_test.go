package platform

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInside(t *testing.T) {
	top := t.TempDir()
	root := filepath.Join(top, "root")
	put(t, filepath.Join(root, "dir", "f"), "")
	put(t, filepath.Join(top, "root2", "f"), "")
	for link, target := range map[string]string{"in": filepath.Join(root, "dir"), "out": top, "alias": root} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]bool{
		"": true, "dir/f": true, "in/f": true, "alias/in/f": true, "out": false, "out/root2/f": false, "../root2": false, "out/root/dir": true,
	} {
		if got, err := Inside(root, filepath.Join(root, path)); err != nil || got != want {
			t.Errorf("%q: %v, %v", path, got, err)
		}
	}
	if got, err := Inside(root, filepath.Join(root, "none")); err == nil || got {
		t.Errorf("a missing path: %v, %v", got, err)
	}
}
