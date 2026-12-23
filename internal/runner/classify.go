package runner

import (
	"bytes"
	"io"
	"os"
	"sync/atomic"

	"github.com/lorexoff/stormo/internal/mask"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/sched"
)

// Classify tells a broken machine from broken code. The reason is empty when
// the failure belongs to the project.
func Classify(stage string, exit int, signal string, diskFull bool) (model.Cause, string) {
	switch {
	case diskFull:
		return model.CauseDisk, "node ran out of disk"
	case signal == "killed" || exit == 137:
		return model.CauseMemory, "process killed, probably out of memory"
	case stage == StageSync:
		return model.CauseSync, "failed while preparing the job on the node"
	case stage == StageServices:
		return model.CauseServices, "failed while preparing the job on the node"
	case stage == StageSetup:
		return model.CauseSetup, ""
	}
	return model.CauseCommand, ""
}

// Mask hides the values in what is written to w. Close must be called.
func Mask(w io.Writer, values []string) io.WriteCloser { return mask.Writer(w, values) }

// diskFull is how the system, and in lower case Go and Node, say it.
var diskFull = []byte("no space left on device")

// diskWatcher notes that a stream spoke of a full disk while the disk was short
// of space: a test can also print those words.
type diskWatcher struct {
	workspace string
	tail      []byte
	full      *atomic.Bool
}

func (w *diskWatcher) Write(p []byte) (int, error) {
	data := bytes.ToLower(append(w.tail, p...))
	// Now, because the space comes back when the command ends.
	if bytes.Contains(data, diskFull) && !w.full.Load() && shortOfSpace(w.workspace) {
		w.full.Store(true)
	}
	w.tail = append([]byte{}, data[max(0, len(data)-len(diskFull)):]...)
	return len(p), nil
}

// diskFree is changed by tests.
var diskFree = platform.DiskFree

// shortOfSpace reports whether the disk of the workspace or that of the
// temporary folder has less space than a node needs to get a job.
func shortOfSpace(workspace string) bool {
	for _, dir := range []string{workspace, os.TempDir()} {
		if free, err := diskFree(dir); err == nil && free < sched.DefaultLimits().MinDisk {
			return true
		}
	}
	return false
}
