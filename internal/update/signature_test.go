package update

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testSums = "0000000000000000000000000000000000000000000000000000000000000000  LICENSE\n"

// sshKeygen runs the real one: what it makes and accepts is the format.
func sshKeygen(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("ssh-keygen", args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// newKey makes an Ed25519 key, and returns its file and its line of allowed_signers.
func newKey(t *testing.T, name string) (file, line string) {
	t.Helper()
	file = filepath.Join(t.TempDir(), name)
	if out, err := sshKeygen(t, "", "-q", "-t", "ed25519", "-N", "", "-C", name, "-f", file); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, err := os.ReadFile(file + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	return file, name + ` namespaces="stormo-release,git" ` + string(pub)
}

func signWith(t *testing.T, file, space, text string) string {
	t.Helper()
	cmd := exec.Command("ssh-keygen", "-Y", "sign", "-n", space, "-f", file)
	cmd.Stdin = strings.NewReader(text)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ssh-keygen -Y sign: %v", err)
	}
	return string(out)
}

func field(parts ...[]byte) []byte {
	var b []byte
	for _, p := range parts {
		b = append(binary.BigEndian.AppendUint32(b, uint32(len(p))), p...)
	}
	return b
}

func number(n *big.Int) []byte {
	b := n.Bytes()
	if b[0]&0x80 != 0 {
		b = append([]byte{0}, b...)
	}
	return b
}

// touchKey signs in software as the Secure Enclave does.
type touchKey struct {
	private *ecdsa.PrivateKey
	blob    []byte
}

func newTouchKey(t *testing.T) touchKey {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point, err := private.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return touchKey{private, field([]byte(typeTouch), []byte("nistp256"), point, []byte("ssh:"))}
}

func (k touchKey) line(name string) string {
	return name + ` namespaces="stormo-release,git" ` + typeTouch + " " + base64.StdEncoding.EncodeToString(k.blob) + "\n"
}

func (k touchKey) sign(t *testing.T, space, text string, flags byte) string {
	t.Helper()
	sum := sha512.Sum512([]byte(text))
	message := append([]byte("SSHSIG"), field([]byte(space), nil, []byte("sha512"), sum[:])...)
	app, inner := sha256.Sum256([]byte("ssh:")), sha256.Sum256(message)
	state := []byte{flags, 0, 0, 0, 7}
	signed := sha256.Sum256(slices.Concat(app[:], state, inner[:]))
	r, s, err := ecdsa.Sign(rand.Reader, k.private, signed[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := append(field([]byte(typeTouch), field(number(r), number(s))), state...)
	return armor(append([]byte("SSHSIG\x00\x00\x00\x01"), field(k.blob, []byte(space), nil, []byte("sha512"), sig)...))
}

func armor(blob []byte) string {
	text := base64.StdEncoding.EncodeToString(blob)
	var b strings.Builder
	b.WriteString("-----BEGIN SSH SIGNATURE-----\n")
	for len(text) > 70 {
		b.WriteString(text[:70] + "\n")
		text = text[70:]
	}
	b.WriteString(text + "\n-----END SSH SIGNATURE-----\n")
	return b.String()
}

func signedBy(t *testing.T, signers, text, signature string) string {
	t.Helper()
	keys, err := parseSigners(signers)
	if err != nil {
		t.Fatal(err)
	}
	key, ok := verify(keys, []byte(text), []byte(signature))
	if !ok {
		return ""
	}
	return key.fingerprint()
}

// The two kinds of key, for the tests that must hold for both.
func bothKinds(t *testing.T, test func(t *testing.T, line string, sign func(space, text string) string)) {
	t.Run("ed25519", func(t *testing.T) {
		file, line := newKey(t, "recovery")
		test(t, line, func(space, text string) string { return signWith(t, file, space, text) })
	})
	t.Run("touch", func(t *testing.T) {
		k := newTouchKey(t)
		test(t, k.line("release"), func(space, text string) string { return k.sign(t, space, text, 1) })
	})
}

// People and scripts check with ssh-keygen and the same file: it must agree.
func TestSignatureAsSSHKeygen(t *testing.T) {
	bothKinds(t, func(t *testing.T, line string, sign func(space, text string) string) {
		dir := t.TempDir()
		signers, sigFile, pub := filepath.Join(dir, "signers"), filepath.Join(dir, "sig"), filepath.Join(dir, "pub")
		os.WriteFile(signers, []byte("# a comment\n\n"+line), 0o600)
		os.WriteFile(pub, []byte(strings.Join(strings.Fields(line)[2:4], " ")+"\n"), 0o600)
		name := strings.Fields(line)[0]
		// The numbers of a signature have not always the same length.
		for range 20 {
			sig := sign(namespace, testSums)
			os.WriteFile(sigFile, []byte(sig), 0o600)
			if out, err := sshKeygen(t, testSums, "-Y", "verify", "-f", signers, "-I", name, "-n", namespace, "-s", sigFile); err != nil {
				t.Fatalf("ssh-keygen refuses it: %v: %s", err, out)
			}
			key := signedBy(t, "# a comment\n\n"+line, testSums, sig)
			if key == "" {
				t.Fatal("refused a good signature")
			}
			if out, err := sshKeygen(t, "", "-l", "-f", pub); err != nil || !strings.Contains(out, key+" ") {
				t.Fatalf("the fingerprint is %s, ssh-keygen says %s (%v)", key, out, err)
			}
		}
	})
}

func TestSignatureRefused(t *testing.T) {
	bothKinds(t, func(t *testing.T, line string, sign func(space, text string) string) {
		sig := sign(namespace, testSums)
		if signedBy(t, line, testSums, sig) == "" {
			t.Fatal("refused a good signature")
		}
		for i := range len(sig) {
			if signedBy(t, line, testSums, sig[:i]) != "" {
				t.Fatalf("accepted a signature cut at %d", i)
			}
			for _, c := range []byte{sig[i] ^ 1, sig[i] ^ 0x20, '\n', '\r', '=', 'A', 0} {
				changed := sig[:i] + string([]byte{c}) + sig[i+1:]
				if c != sig[i] && signedBy(t, line, testSums, changed) != "" {
					t.Fatalf("accepted a signature with byte %d changed from %q to %q", i, sig[i], c)
				}
			}
		}
		// The same below the base64, where each field is.
		blob, err := base64.StdEncoding.DecodeString(strings.Join(strings.Split(strings.TrimSpace(sig), "\n")[1:len(strings.Split(strings.TrimSpace(sig), "\n"))-1], ""))
		if err != nil {
			t.Fatal(err)
		}
		if signedBy(t, line, testSums, armor(blob)) == "" {
			t.Fatal("armor is not that of ssh-keygen")
		}
		for i := range blob {
			for bit := range 8 {
				changed := bytes.Clone(blob)
				changed[i] ^= 1 << bit
				if signedBy(t, line, testSums, armor(changed)) != "" {
					t.Fatalf("accepted a signature with bit %d of byte %d changed", bit, i)
				}
			}
			if signedBy(t, line, testSums, armor(blob[:i])) != "" {
				t.Fatalf("accepted a signature of %d bytes", i)
			}
		}
		if signedBy(t, line, testSums, armor(append(bytes.Clone(blob), 0))) != "" {
			t.Fatal("accepted a signature with a byte more")
		}
		for i := range testSums {
			if signedBy(t, line, testSums[:i]+"x"+testSums[i+1:], sig) != "" {
				t.Fatalf("accepted a text with byte %d changed", i)
			}
		}
		for _, space := range []string{"git", "file", "stormo-release2"} {
			if signedBy(t, line, testSums, sign(space, testSums)) != "" {
				t.Fatalf("accepted a signature made for %s", space)
			}
		}
		_, other := newKey(t, "other")
		if signedBy(t, other+newTouchKey(t).line("another"), testSums, sig) != "" {
			t.Fatal("accepted a signature of another key")
		}
		if signedBy(t, other+line, testSums, sig) == "" {
			t.Fatal("refused the signature of the second key")
		}
		if signedBy(t, line, testSums, "") != "" {
			t.Fatal("accepted no signature")
		}
	})
}

func TestSignatureNeedsATouch(t *testing.T) {
	k := newTouchKey(t)
	for flags, want := range map[byte]bool{0: false, 1: true, 4: false, 5: true} {
		if got := signedBy(t, k.line("release"), testSums, k.sign(t, namespace, testSums, flags)) != ""; got != want {
			t.Errorf("flags %d: accepted is %v", flags, got)
		}
	}
}

func TestNumbersHaveOneForm(t *testing.T) {
	for b, want := range map[string]int64{"\x01": 1, "\x7f": 127, "\x00\x80": 128, "": -1, "\x00": -1, "\x80": -1, "\x00\x7f": -1, "\x00\x00\x80": -1} {
		w := &wire{rest: field([]byte(b))}
		if n := w.number(); w.done() != (want > 0) || want > 0 && n.Int64() != want {
			t.Errorf("%q is %v, good %v", b, n, w.done())
		}
	}
}

func TestSignersFile(t *testing.T) {
	_, one := newKey(t, "release")
	two := newTouchKey(t).line("recovery")
	if keys, err := twoKeys("# text\n\n" + one + two); err != nil || len(keys) != 2 {
		t.Fatalf("two good keys: %v, %v", keys, err)
	}
	words := strings.Fields(one)
	for name, text := range map[string]string{
		"empty":          "",
		"one key":        one,
		"twice the same": one + one,
		"three keys":     one + two + newTouchKey(t).line("third"),
		"placeholder":    one + `recovery namespaces="stormo-release,git" PLACEHOLDER not-a-key` + "\n",
		"no namespaces":  two + "release " + words[2] + " " + words[3] + " c\n",
		"another space":  two + strings.Replace(one, "stormo-release,", "", 1),
		"unknown option": two + strings.Replace(one, "namespaces=", "cert-authority,namespaces=", 1),
		"another type":   two + strings.Replace(one, typeEd25519, typeTouch, 1),
		"short key":      two + strings.Replace(one, words[3], words[3][:len(words[3])-4], 1),
		"not on the curve": one + strings.Join([]string{"release", words[1], typeTouch, base64.StdEncoding.EncodeToString(
			field([]byte(typeTouch), []byte("nistp256"), append([]byte{4}, make([]byte, 64)...), []byte("ssh:")))}, " "),
	} {
		if keys, err := twoKeys(text); err == nil {
			t.Errorf("%s: accepted %v", name, keys)
		}
	}
}

// Until the maintainer gives the keys the file holds none, and then exactly two: a
// line copied badly must not wait for the day of the release.
func TestSignersOfThisProgram(t *testing.T) {
	keys, err := Keys()
	if strings.Contains(allowedSigners, "PLACEHOLDER") {
		if got, _ := parseSigners(allowedSigners); err == nil || len(got) != 0 {
			t.Fatalf("a placeholder is taken as a key: %v, %v", keys, got)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
}
