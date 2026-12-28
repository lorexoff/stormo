package cli

import (
	"encoding/base64"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/model"
)

// A local run follows the rules of a node.
func TestLocalRunNeedsItsSecrets(t *testing.T) {
	t.Setenv("KEY", "of-the-terminal")
	t.Setenv("OTHER", "of-the-terminal")
	l := newLocal(t)
	write(t, filepath.Join(l.app.Cwd, "stormo.yaml"), "project: example\njobs:\n"+
		"  test: { run: env, weight: light, secrets: [KEY], needs: { location: local } }\n", 0o600)
	file := filepath.Join(l.app.Home, "secrets", "example.env")

	l.want(model.ExitNoNode, "run", "test")
	contains(t, l.errs.String(), "secret KEY missing: add it to "+file)
	write(t, file, "KEY=s3cr3t\nUNASKED=x\n", 0o644)
	l.want(model.ExitNoNode, "run", "test")
	contains(t, l.errs.String(), "chmod 600 "+file)
	if _, err := os.Stat(filepath.Join(l.app.Home, "runs")); err == nil {
		t.Error("something ran")
	}

	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	l.want(model.ExitOK, "run", "test", "--follow")
	contains(t, l.out.String(), "KEY=***\n")
	for _, no := range []string{"UNASKED", "OTHER", "of-the-terminal", "s3cr3t"} {
		if strings.Contains(l.out.String(), no) {
			t.Errorf("the job sees %s", no)
		}
	}
}

// From stormo.yaml to each command: the setup of the project sees only
// setup.secrets, the job only its own, and nothing runs if a name is missing.
func TestSecretsFromTheFileToTheCommands(t *testing.T) {
	const all = "API_KEY=s3cr3t-1\nDEPS_KEY=s3cr3t-2\nNPM_TOKEN=s3cr3t-3\nUNASKED=s3cr3t-4\n"
	const withoutToken = "API_KEY=s3cr3t-1\nDEPS_KEY=s3cr3t-2\n"
	for name, needs := range map[string]string{"node": "{}", "local": "{ location: local }"} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			ran := filepath.Join(t.TempDir(), "ran")
			write(t, filepath.Join(w.app.Cwd, "stormo.yaml"), `project: example
setup: { run: "echo x >>'`+ran+`'; env | sed 's/^/project /'", secrets: [NPM_TOKEN] }
jobs:
  test:
    weight: light
    needs: `+needs+`
    setup: { run: "env | sed 's/^/setup /'", secrets: [DEPS_KEY] }
    run: env | sed 's/^/run /'
    secrets: [API_KEY]
`, 0o600)
			file := filepath.Join(w.app.Home, "secrets", "example.env")
			write(t, file, all, 0o600)
			w.agent("n1")
			w.want(model.ExitOK, "run", "test", "--follow")
			out := w.out.String()
			for who, want := range map[string]string{"project": "NPM_TOKEN", "setup": "API_KEY DEPS_KEY", "run": "API_KEY"} {
				for _, secret := range []string{"API_KEY", "DEPS_KEY", "NPM_TOKEN", "UNASKED"} {
					if has := strings.Contains(out, who+" "+secret+"=***\n"); has != strings.Contains(want, secret) {
						t.Errorf("%s: %s present: %v", who, secret, has)
					}
				}
			}
			if strings.Contains(out, "s3cr3t") {
				t.Errorf("a value is shown:\n%s", out)
			}
			if read(t, ran) != "x\n" {
				t.Fatal("the setup did not run once")
			}

			code := model.ExitNoNode
			if name == "local" {
				write(t, file, withoutToken, 0o600)
			} else { // gone when the job is about to start
				code = model.ExitConfig
				w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
					if strings.HasSuffix(r.URL.Path, "/confirm") {
						write(t, file, withoutToken, 0o600)
					}
					real.ServeHTTP(rw, r)
				})
			}
			w.want(code, "run", "test", "--fresh")
			contains(t, w.out.String()+w.errs.String(), "secret NPM_TOKEN missing: add it to "+file)
			if name == "node" { // once the node has told, it is refused at once
				w.setIntercept(nil)
				// One that is queued just before that ends with the same code, and is no refusal.
				eventually(t, "the refusal", func() bool {
					return w.run("run", "test", "--fresh") == model.ExitNoNode && !strings.Contains(w.errs.String(), "queued")
				})
				contains(t, w.errs.String(), "n1: secret NPM_TOKEN missing: add it to secrets/example.env")
			}
			if read(t, ran) != "x\n" {
				t.Error("the setup ran without its secret")
			}
		})
	}
}

// A viewer reads logs and results: a job that shows the files of the machine it
// runs on must not give away what is in them. This one is all at once, and the job
// prints every private file that is not the code or the output of a job.
func TestSecretsOfTheMachineAreHidden(t *testing.T) {
	long := regexp.MustCompile(`[0-9A-Za-z+/=_-]{40,}`)
	for name, needs := range map[string]string{"node": "{}", "local": "{ location: local }"} {
		t.Run(name, func(t *testing.T) {
			s, c, n := newLocal(t), newLocal(t), newLocal(t)
			home := s.app.Home
			c.app.Home, n.app.Home = home, home
			defer s.started("server", "--listen", "127.0.0.1:0")()
			s.listening(filepath.Join(home, "server"))
			c.app.Stdin = strings.NewReader(read(t, filepath.Join(home, "server", "access")))
			c.want(model.ExitOK, "connect", "-")
			c.want(model.ExitOK, "node", "enroll", "n1")
			n.app.Stdin = strings.NewReader(c.out.String())
			defer n.started("agent", "--join", "-")()
			eventually(t, "node online", func() bool {
				c.run("status", "--brief")
				return strings.HasPrefix(c.out.String(), "Stormo: 1 node ready")
			})
			// Another join is under way, and one file was left broken by an editor. An
			// agent that cannot read its own takes no job: there it is the other one.
			agentConfig := filepath.Join(home, "agent", "config.yaml")
			write(t, filepath.Join(home, "agent", "joining.yaml"), "token: "+newToken()+"\ncode: "+newToken()+"\n\t: [broken\n", 0o600)
			if name == "local" {
				write(t, agentConfig, read(t, agentConfig)+"\t: [broken\n", 0o600)
			}

			// Not what is of the jobs, nor the certificate, which is shown to anybody.
			others := regexp.MustCompile(`^(runs|agent/work|agent/spool|server/(archive|leases|stormo\.db.*|cert\.pem))(/|$)`)
			var files, words []string
			err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
				rel, _ := filepath.Rel(home, path)
				switch {
				case err != nil:
					return err
				case others.MatchString(rel) && d.IsDir():
					return fs.SkipDir
				case others.MatchString(rel) || d.IsDir():
					return nil
				}
				if found := long.FindAllString(read(t, path), -1); found != nil {
					files, words = append(files, rel), append(words, found...)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"agent/config.yaml", "agent/joining.yaml", "config.yaml", "server/access", "server/api-token", "server/key.pem"}; !slices.Equal(files, want) {
				t.Fatalf("files with a long word: %q, want %q", files, want)
			}
			write(t, filepath.Join(c.app.Cwd, "stormo.yaml"), `project: example
jobs:
  test:
    weight: light
    needs: `+needs+`
    suite:
      type: junit
      reports: [report.xml]
      run: |
        root=$PWD; cd '`+home+`'
        cat `+strings.Join(files, " ")+`
        tr -d '\n' <server/api-token | base64 | tr -d '\n'; echo " in Base64"
        echo "<testsuite><testcase name='t' classname='c'><failure message='it is $(cat server/api-token)'/></testcase></testsuite>" >"$root/report.xml"
        exit 1
`, 0o600)
			c.want(model.ExitJobFailed, "run", "test", "--follow", "--json")
			v := view(t, c.out.String())
			if v.Job.Outcome.Tests == nil || len(v.Job.Outcome.Tests.Failures) != 1 {
				t.Fatalf("%+v", v.Job.Outcome)
			}
			contains(t, v.Job.Outcome.Tests.Failures[0].Message, "it is ***")
			log := read(t, filepath.Join(home, "runs", v.Job.ID, "log"))
			contains(t, log, "token: ***\n", "[broken", "stormo://127.0.0.1:", "PRIVATE KEY-----\n***\n***\n***\n-----END", "in Base64")
			words = append(words, base64.RawStdEncoding.EncodeToString([]byte(strings.TrimSpace(read(t, filepath.Join(home, "server", "api-token"))))))
			for _, word := range words {
				if strings.Contains(log+c.out.String()+c.errs.String(), word) {
					t.Errorf("%q is shown", word)
				}
			}
			if t.Failed() {
				t.Log(log)
			}
		})
	}
}
