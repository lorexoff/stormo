package scripts

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A gh with one draft, whose files are in $ASSETS. It proves what was built from
// the commit $BUILT, but not the file $UNPROVED.
const signGh = `#!/bin/sh
case "$1 $2" in
"release view") echo "$DRAFT" ;;
"release download") cp "$ASSETS"/* "$7" ;;
"attestation verify")
	[ "$3" != "$UNPROVED" ] && [ "$4 $5 $6 $7 $8 $9 ${10} ${11} ${12}" = "--repo lorexoff/stormo --signer-workflow lorexoff/stormo/.github/workflows/release.yml --source-ref refs/tags/v0.3.1 --source-digest $BUILT --deny-self-hosted-runners" ] ;;
"release upload") cp "$4" "$UPLOADED" ;;
*) exit 1 ;;
esac
`

// The program of the release: "update --check --from FOLDER VERSION".
const signProgram = `#!/bin/sh
[ "$1 $2 $3 $5" = "update --check --from v0.3.1" ] && [ "$SSH_SK_PROVIDER" = /usr/lib/ssh-keychain.dylib ] &&
	ssh-keygen -Y verify -f "$SIGNERS" -I release -n stormo-release -s "$4/SHA256SUMS.sig" <"$4/SHA256SUMS"
`

func TestSignOnlyWhatWasProved(t *testing.T) {
	root := t.TempDir()
	write := func(name, content string) string {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		return file
	}
	read := func(name string) string {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	run := func(env []string, name string, args ...string) (string, error) {
		cmd := exec.Command(name, args...)
		cmd.Dir = root
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	plain := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	must := func(name string, args ...string) string {
		out, err := run(plain, name, args...)
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}
		return out
	}
	key := func(name string) string {
		file := filepath.Join(root, name)
		must("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", name, "-f", file)
		return file
	}
	release, stranger := key("release"), key("stranger")
	signers := write("internal/update/allowed_signers", `release namespaces="stormo-release,git" `+read(release+".pub"))
	script, err := os.ReadFile("sign.sh")
	if err != nil {
		t.Fatal(err)
	}
	write("scripts/sign.sh", string(script))
	write("bin/gh", signGh)

	// A tag signed with PGP: by gpg with a key of this test or, without gpg, an
	// object made by hand and a gpg that says it is good.
	gpg, gpgErr := exec.LookPath("gpg")
	if gpgErr == nil {
		// Short: the socket of the agent does not fit in a long path.
		home, err := os.MkdirTemp("/tmp", "gpg")
		if err != nil {
			t.Fatal(err)
		}
		plain = append(plain, "GNUPGHOME="+home)
		t.Cleanup(func() {
			_, _ = run(plain, "gpgconf", "--kill", "all")
			_ = os.RemoveAll(home)
		})
		must(gpg, "--batch", "--passphrase", "", "--quick-gen-key", "ana <ana@web>", "ed25519", "sign", "never")
	} else {
		write("bin/gpg", "#!/bin/sh\nprintf '[GNUPG:] NEWSIG\\n[GNUPG:] GOODSIG 0 ana\\n[GNUPG:] VALIDSIG 0\\n[GNUPG:] TRUST_ULTIMATE 0\\n'\n")
	}

	git := func(args ...string) string {
		return must("git", append([]string{"-c", "user.name=ana", "-c", "user.email=ana@web", "-c", "gpg.format=ssh",
			"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
	}
	git("init", "-q")
	git("add", "scripts", "internal")
	git("commit", "-q", "-m", "one")
	built := git("rev-parse", "HEAD")
	git("-c", "user.signingkey="+release, "tag", "-s", "-m", "v0.3.0", "v0.3.0")

	for _, c := range []struct {
		name string
		// What is not as in a good release.
		tag, key, draft, built, unproved, add, drop, change, want string
	}{
		{name: "good"},
		{name: "no tag", tag: "-", want: "there is no tag"},
		{name: "a tag without signature", tag: "unsigned", want: "there is no tag"},
		{name: "a tag of another key", tag: stranger, want: "there is no tag"},
		{name: "a tag signed with PGP", tag: "pgp", want: "there is no tag"},
		{name: "an old signed tag under this name", tag: "old", want: "says another version"},
		{name: "a tag of a tag", tag: "nested", want: "is not of a commit"},
		{name: "published", draft: "false", want: "is not a draft"},
		{name: "built from another commit", built: strings.Repeat("0", 40), want: "does not prove"},
		{name: "no attestation", unproved: "LICENSE", want: "does not prove"},
		{name: "a file that is not in the checksums", add: "extra", want: "does not say what"},
		{name: "a file that is missing", drop: "LICENSE", want: "does not say what"},
		{name: "a file that changed", change: "LICENSE", want: "does not say what"},
		{name: "no program for one system", drop: "stormo_v0.3.1_linux_amd64", want: "the draft has no stormo_v0.3.1_linux_amd64"},
		{name: "a key that the program does not know", key: stranger, want: "nothing was uploaded"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _ = run(plain, "git", "tag", "-d", "v0.3.1")
			switch c.tag {
			case "-":
			case "pgp":
				if gpgErr == nil {
					git("-c", "gpg.format=openpgp", "-c", "user.signingkey=ana@web", "tag", "-s", "-m", "v0.3.1", "v0.3.1")
					break
				}
				object := write("pgp", "object "+built+"\ntype commit\ntag v0.3.1\ntagger ana <ana@web> 0 +0000\n\nv0.3.1\n"+
					"-----BEGIN PGP SIGNATURE-----\n\nAAAA\n-----END PGP SIGNATURE-----\n")
				git("update-ref", "refs/tags/v0.3.1", git("hash-object", "-t", "tag", "-w", object))
			case "old":
				git("update-ref", "refs/tags/v0.3.1", git("rev-parse", "refs/tags/v0.3.0"))
			case "nested":
				git("-c", "user.signingkey="+release, "tag", "-s", "-m", "v0.3.1", "v0.3.1", "refs/tags/v0.3.0")
			case "unsigned":
				git("tag", "-a", "-m", "v0.3.1", "v0.3.1")
			default:
				signer := c.tag
				if signer == "" {
					signer = release
				}
				git("-c", "user.signingkey="+signer, "tag", "-s", "-m", "v0.3.1", "v0.3.1")
			}
			folder := "assets/" + c.name + "/"
			sums := ""
			for _, name := range []string{"LICENSE", "stormo_v0.3.1_darwin_arm64", "stormo_v0.3.1_darwin_amd64",
				"stormo_v0.3.1_linux_arm64", "stormo_v0.3.1_linux_amd64"} {
				// A missing program is missing from the checksums too.
				if name == c.drop && name != "LICENSE" {
					continue
				}
				write(folder+name, signProgram)
				sums += fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(signProgram)), name)
				if name == c.drop {
					if err := os.Remove(filepath.Join(root, folder, name)); err != nil {
						t.Fatal(err)
					}
				}
			}
			write(folder+"SHA256SUMS", sums)
			if c.add != "" {
				write(folder+c.add, "x")
			}
			if c.change != "" {
				write(folder+c.change, "x")
			}
			if c.draft == "" {
				c.draft = "true"
			}
			if c.built == "" {
				c.built = built
			}
			if c.key == "" {
				c.key = release
			}
			uploaded := filepath.Join(t.TempDir(), "sig")
			out, err := run(append(plain, "PATH="+filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
				"ASSETS="+filepath.Join(root, folder), "DRAFT="+c.draft, "BUILT="+c.built, "UNPROVED="+c.unproved,
				"UPLOADED="+uploaded, "SIGNERS="+signers, "SSH_SK_PROVIDER="),
				"sh", filepath.Join(root, "scripts", "sign.sh"), "v0.3.1", c.key)
			_, sent := os.Stat(uploaded)
			if c.want == "" {
				if err != nil || sent != nil || !strings.Contains(out, "gh release edit v0.3.1") {
					t.Fatalf("%v, %v: %s", err, sent, out)
				}
				return
			}
			if err == nil || sent == nil || !strings.Contains(out, c.want) {
				t.Errorf("%v, uploaded %v: %s", err, sent == nil, out)
			}
			// No touch is asked for what is in doubt.
			if c.want != "nothing was uploaded" && strings.Contains(out, "touch") {
				t.Errorf("it asked for a touch: %s", out)
			}
		})
	}
}
