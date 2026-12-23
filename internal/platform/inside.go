package platform

import "path/filepath"

// Inside reports whether path is root or below it once every link is followed.
func Inside(root, path string) (bool, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false, err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return false, err
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel), err
}
