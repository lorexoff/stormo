package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
)

// saved says which job a run folder holds: ids start again when the data of the
// coordinator is reset.
type saved struct {
	Created  time.Time `json:"created"`
	Complete bool      `json:"complete"`
	Failure  string    `json:"failure,omitempty"` // why the last download did not finish
}

// download saves log and artifacts in the folder of the run, once: a complete
// copy is left alone, also when the coordinator has pruned its own since.
func (a *App) download(ctx context.Context, c *client, dir string, j model.Job) error {
	id := j.ID
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	unlock, err := a.lock(ctx, filepath.Join(dir, "lock"), "another command that is saving these results")
	if err != nil {
		return err
	}
	defer unlock()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	const marker = "saved.json"
	var have saved
	unfinished := false // an earlier download of this job did not finish
	if b, err := nowait.ReadFileIn(root, marker); err == nil && json.Unmarshal(b, &have) == nil {
		switch {
		case !have.Created.Equal(j.Created):
			if err := empty(root, dir); err != nil {
				return err
			}
			have = saved{}
		case have.Complete:
			return nil
		default:
			unfinished = true
		}
	}
	mark := func(complete bool, failure string) error {
		b, err := json.Marshal(saved{j.Created, complete, failure})
		if err != nil {
			return err
		}
		return writeFile(filepath.Join(dir, marker), b)
	}
	why := have.Failure
	if why == "" && unfinished {
		why = "an earlier download was interrupted"
	}
	if err := mark(false, why); err != nil {
		return err
	}
	served, err := a.fetchResults(ctx, c, root, id)
	switch {
	case err != nil:
		return errors.Join(err, mark(false, strings.ReplaceAll(err.Error(), "\n", "; ")))
	case unfinished && !served:
		// Pruned by the coordinator: nothing came, so nothing was made good.
		return fmt.Errorf("%s; the coordinator has nothing more to send", why)
	}
	return mark(true, "")
}

// empty removes all but the lock, which is held.
func empty(root *os.Root, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == "lock" {
			continue
		}
		if err := root.RemoveAll(e.Name()); err != nil {
			return err
		}
	}
	return nil
}

// fetchResults saves what the coordinator has and an earlier try has not: every
// file with its final name is whole. served is false if it had nothing although an
// attempt has started.
func (a *App) fetchResults(ctx context.Context, c *client, root *os.Root, id string) (served bool, err error) {
	// fetch passes the content of a path of the job to save.
	started := false
	fetch := func(path string, save func(io.Reader) error) error {
		ctx, s := watch(ctx)
		defer s.stop()
		res, err := c.do(ctx, "GET", "/v1/jobs/"+id+"/"+path, nil)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		started = started || res.Header.Get(api.HeaderLease) != ""
		return save(s.Reader(res.Body))
	}
	whole := false // the log is here
	if info, err := root.Stat("log"); err == nil && info.Size() > 0 {
		// Its last byte tells whether the coordinator still has it.
		err := fetch("log?from="+strconv.FormatInt(info.Size()-1, 10), func(r io.Reader) error {
			n, err := io.Copy(io.Discard, io.LimitReader(r, 2))
			served, whole = n > 0, n <= 1
			return err
		})
		if err != nil {
			return false, err
		}
	}
	saveLog := func(r io.Reader) error {
		if err := create(root, "log.part", os.O_TRUNC, r); err != nil {
			return err
		}
		// The coordinator forgets old logs: the copy made before stays.
		part, err := root.Stat("log.part")
		served = err == nil && part.Size() > 0
		if _, old := root.Stat("log"); err == nil && part.Size() == 0 && old == nil {
			return root.Remove("log.part")
		}
		return root.Rename("log.part", "log")
	}
	if !whole {
		if err := fetch("log", saveLog); err != nil {
			return false, err
		}
	}
	var names []string
	if err := c.call(ctx, callLimit, "GET", "/v1/jobs/"+id+"/artifacts", nil, &names); err != nil {
		return false, err
	}
	served = served || len(names) > 0 || !started
	if len(names) == 0 {
		return served, nil
	}
	here := map[string]bool{} // by the exact name, also where the disk ignores case
	err = fs.WalkDir(root.FS(), "artifacts", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			here[strings.TrimPrefix(p, "artifacts/")] = true
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
	if err != nil {
		return false, err
	}
	var refused []error
	for i, name := range names {
		if here[name] {
			continue
		}
		if ctx.Err() != nil {
			refused = append(refused, fmt.Errorf("no time was left for the last %s, from %q", model.Count(len(names)-i, "artifact"), name))
			break
		}
		// The name comes from a node, which runs project code.
		if !filepath.IsLocal(filepath.FromSlash(name)) {
			refused = append(refused, fmt.Errorf("refusing artifact path %q", name))
			continue
		}
		parts := strings.Split(name, "/")
		for i := range parts {
			parts[i] = url.PathEscape(parts[i])
		}
		err := fetch("artifacts/"+strings.Join(parts, "/"), func(r io.Reader) error {
			return saveArtifact(root, name, r)
		})
		if err != nil {
			refused = append(refused, fmt.Errorf("artifact %q: %w", name, err))
		}
	}
	return served, errors.Join(refused...)
}

// saveArtifact writes artifacts/<name> without ever leaving root.
func saveArtifact(root *os.Root, name string, r io.Reader) error {
	target := filepath.Join("artifacts", filepath.FromSlash(name))
	if err := root.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	// Under another name until it is whole: this process can be killed.
	const part = "artifact.part"
	err := create(root, part, os.O_TRUNC, r)
	if err == nil {
		if _, there := root.Lstat(target); there == nil {
			err = &fs.PathError{Op: "save", Path: target, Err: fs.ErrExist}
		} else {
			err = root.Rename(part, target)
		}
	}
	if err != nil {
		_ = root.Remove(part)
	}
	return err
}

func create(root *os.Root, name string, flag int, r io.Reader) error {
	// A job of this computer can put a pipe where a later result goes.
	f, err := nowait.OpenFileIn(root, name, os.O_CREATE|os.O_WRONLY|flag)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Close())
}
