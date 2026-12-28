package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// addressesName is where a client, and apart from it a node, keeps the other
// addresses of its coordinator. It holds no secret, and says only where to try:
// who the coordinator is stays in the configuration, which nothing here writes.
const addressesName = "addresses.json"

type addressList struct {
	Coordinator string   `json:"coordinator"` // its fingerprint, or its URL without one
	Addresses   []string `json:"addresses"`
}

// addressBook is safe for use from several goroutines.
type addressBook struct {
	path, of string

	mu   sync.Mutex
	held bool // in memory and not in the file, until keep
	kept []string
}

func newAddressBook(dir, coordinator, fingerprint string) *addressBook {
	of := fingerprint
	if of == "" {
		of = coordinator
	}
	return &addressBook{path: filepath.Join(dir, addressesName), of: of}
}

func (a *App) nodeAddresses(cfg agentConfig) *addressBook {
	return newAddressBook(filepath.Dir(a.agentConfigPath()), cfg.Coordinator, cfg.Fingerprint)
}

// hold starts from the addresses of an access string and writes nothing: what it
// is for has not worked yet.
func (b *addressBook) hold(also string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held, b.kept = true, tlsid.Tellable(strings.Split(also, ","))
}

// keep writes what was held.
func (b *addressBook) keep() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held && len(b.kept) > 0 {
		b.write(b.kept)
	}
	b.held = false
}

// list returns none if the file is missing, damaged or of another coordinator.
func (b *addressBook) list() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.read()
}

// learn takes the addresses of the header of an answer; without one nothing changes.
func (b *addressBook) learn(header string) {
	if header == "" {
		return
	}
	told := tlsid.Tellable(strings.Split(header, ","))
	b.mu.Lock()
	defer b.mu.Unlock()
	if slices.Equal(told, b.read()) {
		return
	}
	if b.held {
		b.kept = told
		return
	}
	b.write(told)
}

func (b *addressBook) read() []string {
	if b.held {
		return b.kept
	}
	f, err := nowait.Open(b.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var l addressList
	if json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&l) != nil || l.Coordinator != b.of {
		return nil
	}
	return tlsid.Tellable(l.Addresses)
}

// write can fail: the addresses are then learned again from a later answer.
func (b *addressBook) write(addresses []string) {
	_ = archive.WriteAtomic(b.path, 0o600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(addressList{b.of, addresses})
	})
}

// withoutURL drops the `Post "https://...":` of net/http from a failure to reach the
// coordinator at any of its addresses, which says them itself.
func withoutURL(err error) error {
	var (
		none *tlsid.NoAddress
		u    *url.Error
	)
	if errors.As(err, &none) && errors.As(err, &u) {
		return none
	}
	return err
}
