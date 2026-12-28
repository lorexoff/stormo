// Package live is what a running server and agent tell "stormo update" on the same
// computer, through files in their home: run/server.json, run/agent.json, and
// agent/hold, whose lock asks the agent to start no job. Jobs run as the same user
// and can write there: what a file says decides when to wait, never what to run,
// and none is waited for.
package live

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
)

// Process is who wrote a state. The file stays when it ends, however it ends.
type Process struct {
	Version string    `json:"version"`
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
}

// Self is this process, started now.
func Self(version string) Process {
	return Process{Version: version, PID: os.Getpid(), Started: time.Now()}
}

// Alive says whether a process with that number runs. After a crash it can be
// another one that got the number.
func (p Process) Alive() bool { return p.PID > 0 && syscall.Kill(p.PID, 0) == nil }

// Server is the state of the coordinator. It is written just before the first
// request is let in. So until the file names a version, no server of that version
// has let anybody write in the database, and without a file nobody knows.
type Server struct {
	Process
	Ready bool `json:"ready"` // has been, since it started, as /readyz means it
}

// Agent is the state of the agent.
type Agent struct {
	Process
	// Jobs are those that a stop would interrupt, or whose result is only in memory.
	Jobs int `json:"jobs"`
	// Held is the ID of the Hold because of which no job starts.
	Held string `json:"held,omitempty"`
	// Heartbeat is when the coordinator last accepted one from this process.
	Heartbeat time.Time `json:"heartbeat,omitzero"`
	// Coordinator is its version, "" if it does not tell.
	Coordinator string `json:"coordinator,omitempty"`
}

// Idle says that no job runs, and none starts as long as h is not freed.
func (a Agent) Idle(h *Hold) bool { return a.Alive() && a.Held == h.ID && a.Jobs == 0 }

func stateFile(home, role string) string { return filepath.Join(home, "run", role+".json") }

// ReadServer returns the last state of the server of a home. An error means that
// nothing is known: an earlier version, a full disk, a file that is not ours.
func ReadServer(home string) (s Server, err error) { return s, read(stateFile(home, "server"), &s) }

// ReadAgent is ReadServer for the agent.
func ReadAgent(home string) (a Agent, err error) { return a, read(stateFile(home, "agent"), &a) }

func read(path string, v any) error {
	f, err := nowait.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	model.Clean(v, 200, 0) // it is shown to a person
	return nil
}

// WriteServer replaces the state of the server, to last: whether to put a database
// back depends on it. After an error there is none, rather than an old one.
func WriteServer(home string, s Server) error {
	return write(stateFile(home, "server"), s, func(path string, b []byte) error {
		return archive.WriteAtomic(path, 0o600, func(w io.Writer) error {
			_, err := w.Write(b)
			return err
		})
	})
}

// WriteAgent is WriteServer for the agent, one call at a time. It comes with every
// heartbeat, so the disk is not made to write it at once: after a power cut the
// process is gone anyway.
func WriteAgent(home string, a Agent) error {
	return write(stateFile(home, "agent"), a, func(path string, b []byte) error {
		part := path + ".part"
		if err := os.Remove(part); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Only a new file: one that a job put there could be a pipe.
		f, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: in the home of Stormo
		if err != nil {
			return err
		}
		_, err = f.Write(b)
		if err = errors.Join(err, f.Close()); err == nil {
			err = os.Rename(part, path)
		}
		if err != nil {
			_ = os.Remove(part)
		}
		return err
	})
}

func write(path string, v any, replace func(string, []byte) error) error {
	b, err := json.Marshal(v)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err == nil {
		err = replace(path, b)
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

func holdFile(home string) string { return filepath.Join(home, "agent", "hold") }

// Hold keeps the agent of a home from starting jobs, until Free or the end of this
// process. An agent that starts meanwhile is held too.
type Hold struct {
	ID string // new each time: an old state cannot pass for an answer to this one
	f  *os.File
}

// ErrHeld means that another process has the hold.
var ErrHeld = errors.New("another \"stormo update\" is running here, or a job keeps the file locked")

// holdPatience is for the moment in which the agent itself has the lock, to look.
const holdPatience = time.Second

// TakeHold asks the agent of a home to start no job. It has done so when its state
// is Idle.
func TakeHold(home string) (*Hold, error) {
	path := holdFile(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := nowait.OpenFile(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	for end := time.Now().Add(holdPatience); ; time.Sleep(10 * time.Millisecond) {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(end) {
			break
		}
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		err = fmt.Errorf("%s: %w", path, ErrHeld)
	}
	h := &Hold{ID: rand.Text(), f: f}
	if err == nil {
		err = f.Truncate(0)
	}
	if err == nil {
		_, err = f.WriteAt([]byte(h.ID), 0)
	}
	if err != nil {
		h.Free()
		return nil, err
	}
	return h, nil
}

// Free lets the agent start jobs again, within a second or so. The file stays:
// removed, it could be the one that somebody else has just locked.
func (h *Hold) Free() { _ = h.f.Close() }

// Held says whether somebody has the hold of a home, and its ID, which is empty
// for a moment at first. A file that cannot be locked holds nobody.
func Held(home string) (id string, held bool) {
	f, err := nowait.Open(holdFile(home))
	if err != nil {
		return "", false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		return "", false
	}
	b, _ := io.ReadAll(io.LimitReader(f, 64))
	return string(b), true
}
