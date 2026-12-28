// Package update takes a release of Stormo and puts it in the place of the
// program that runs. A release is good if one of the keys inside this program
// signed its checksums: where the files come from does not count.
package update

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/sha512"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
)

// namespace is signed too: the same key signs the git tags, and a signature made
// for one thing is not good for the other.
const namespace = "stormo-release"

const (
	typeEd25519 = "ssh-ed25519"
	typeTouch   = "sk-ecdsa-sha2-nistp256@openssh.com" // P-256 in a chip that asks for a finger
)

//go:embed allowed_signers
var allowedSigners string

// Keys returns the fingerprints of the two keys that sign the releases. No
// release can be made while it fails.
func Keys() ([]string, error) { return twoKeys(allowedSigners) }

func twoKeys(text string) ([]string, error) {
	keys, err := parseSigners(text)
	if err != nil {
		return nil, err
	}
	if len(keys) != 2 || bytes.Equal(keys[0].blob, keys[1].blob) {
		return nil, errors.New("allowed_signers must have two different keys")
	}
	return []string{keys[0].fingerprint(), keys[1].fingerprint()}, nil
}

// A publicKey checks the signatures of one key.
type publicKey struct {
	blob  []byte // as SSH writes it
	kind  string
	check func(message []byte, sig *wire) bool
}

// fingerprint is what ssh-keygen -l shows.
func (k publicKey) fingerprint() string {
	sum := sha256.Sum256(k.blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// parseSigners reads an allowed_signers file. It knows only the lines we write:
// skipping one, or an option that ssh-keygen obeys, would make the two disagree.
func parseSigners(text string) ([]publicKey, error) {
	var keys []publicKey
	for i, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		bad := func(why string) ([]publicKey, error) {
			return nil, fmt.Errorf("allowed_signers, line %d: %s", i+1, why)
		}
		if len(f) < 4 {
			return bad(`want: name namespaces="` + namespace + `" type key`)
		}
		spaces, ok := strings.CutPrefix(f[1], `namespaces="`)
		spaces, closed := strings.CutSuffix(spaces, `"`)
		if !ok || !closed || !slices.Contains(strings.Split(spaces, ","), namespace) {
			return bad(`the only option must be namespaces, with ` + namespace)
		}
		blob, err := base64.StdEncoding.Strict().DecodeString(f[3])
		if err != nil {
			return bad("this is not a key")
		}
		key, ok := parseKey(blob)
		if !ok || key.kind != f[2] {
			return bad("this is not a key of type " + typeEd25519 + " or " + typeTouch)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func parseKey(blob []byte) (publicKey, bool) {
	r := &wire{rest: blob}
	key := publicKey{blob: blob, kind: string(r.str())}
	switch key.kind {
	case typeEd25519:
		pub := r.str()
		if !r.done() || len(pub) != ed25519.PublicKeySize {
			return publicKey{}, false
		}
		key.check = func(message []byte, sig *wire) bool {
			s := sig.str()
			return sig.done() && ed25519.Verify(pub, message, s)
		}
	case typeTouch:
		curve, point, application := string(r.str()), r.str(), r.str()
		if !r.done() || curve != "nistp256" {
			return publicKey{}, false
		}
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
		if err != nil {
			return publicKey{}, false
		}
		key.check = func(message []byte, sig *wire) bool {
			pair := &wire{rest: sig.str()}
			r, s := pair.number(), pair.number()
			state := sig.take(5) // flags, then a counter
			// Bit 0: somebody touched it. ssh-keygen -Y verify does not ask for it.
			if !pair.done() || !sig.done() || state[0]&1 == 0 {
				return false
			}
			app, sum := sha256.Sum256(application), sha256.Sum256(message)
			signed := sha256.Sum256(slices.Concat(app[:], state, sum[:]))
			return ecdsa.Verify(pub, signed[:], r, s)
		}
	default:
		return publicKey{}, false
	}
	return key, true
}

// verify returns the key that signed text, for a signature in the format of
// "ssh-keygen -Y sign" (PROTOCOL.sshsig of OpenSSH).
func verify(keys []publicKey, text, signature []byte) (publicKey, bool) {
	const begin, end = "-----BEGIN SSH SIGNATURE-----\n", "\n-----END SSH SIGNATURE-----\n"
	body, ok := strings.CutPrefix(string(signature), begin)
	body, ended := strings.CutSuffix(body, end)
	if !ok || !ended || strings.Contains(body, "\r") { // the decoder would skip it
		return publicKey{}, false
	}
	blob, err := base64.StdEncoding.Strict().DecodeString(body)
	if err != nil {
		return publicKey{}, false
	}
	const magic = "SSHSIG"
	r := &wire{rest: blob}
	head := string(r.take(len(magic) + 4))
	signer, space, reserved, hash := r.str(), string(r.str()), r.str(), string(r.str())
	sig := &wire{rest: r.str()}
	if !r.done() || head != magic+"\x00\x00\x00\x01" || space != namespace || len(reserved) != 0 || hash != "sha512" {
		return publicKey{}, false
	}
	i := slices.IndexFunc(keys, func(k publicKey) bool { return bytes.Equal(k.blob, signer) })
	if i < 0 || string(sig.str()) != keys[i].kind {
		return publicKey{}, false
	}
	sum := sha512.Sum512(text)
	message := []byte(magic)
	for _, part := range [][]byte{[]byte(namespace), nil, []byte(hash), sum[:]} {
		message = binary.BigEndian.AppendUint32(message, uint32(len(part))) //nolint:gosec // G115: 64 bytes at most
		message = append(message, part...)
	}
	if !keys[i].check(message, sig) {
		return publicKey{}, false
	}
	return keys[i], true
}

// wire reads the binary format of SSH. After a mistake it gives nothing more, and
// done says no.
type wire struct {
	rest []byte
	bad  bool
}

func (w *wire) done() bool { return !w.bad && len(w.rest) == 0 }

func (w *wire) take(n int) []byte {
	if w.bad || n > len(w.rest) {
		w.bad = true
		return nil
	}
	b := w.rest[:n:n]
	w.rest = w.rest[n:]
	return b
}

func (w *wire) str() []byte {
	b := w.take(4)
	if b == nil {
		return nil
	}
	n := binary.BigEndian.Uint32(b)
	if uint64(n) > uint64(len(w.rest)) {
		w.bad = true
		return nil
	}
	return w.take(int(n))
}

// number reads a positive number, in the only way to write it.
func (w *wire) number() *big.Int {
	b := w.str()
	if len(b) == 0 || b[0]&0x80 != 0 || b[0] == 0 && (len(b) == 1 || b[1]&0x80 == 0) {
		w.bad = true
	}
	return new(big.Int).SetBytes(b)
}
