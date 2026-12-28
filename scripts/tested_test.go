// Package scripts holds the tests of the scripts of this folder.
package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A gh that answers from the files of $GH_FILES, filtered by the real jq.
const fakeGh = `#!/bin/sh
case $2 in
*/artifacts\?name=tree-$GH_TREE\&*) file=artifacts ;;
*/runs/*) file=run-${2##*/} ;;
*/commits/$GITHUB_SHA/pulls) file=pulls ;;
*/contents/.github/workflows/ci.yml\?ref=abc) file=ci ;;
*) exit 1 ;;
esac
[ -f "$GH_FILES/$file" ] || { echo '{"message":"Not Found"}'; exit 1; }
exec jq -r "$4" "$GH_FILES/$file"
`

func TestTestedOnlyByAGreenRunOfThisRepository(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("no jq")
	}
	script, err := filepath.Abs("tested.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=ana", "-c", "user.email=ana@web", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(".github/workflows/ci.yml", "name: ci\n")
	git("add", ".github")
	git("commit", "-q", "-m", "one")
	blob := git("rev-parse", "HEAD:.github/workflows/ci.yml")
	tree := git("rev-parse", "HEAD^{tree}")
	write("gh", fakeGh)

	const artifacts = `{"artifacts":[{"expired":false,"workflow_run":{"id":7}}]}`
	good := map[string]string{
		"id": "7", "conclusion": `"success"`, "event": `"pull_request"`, "path": `".github/workflows/ci.yml"`,
		"head": `"ana/web"`, "repo": `"ana/web"`, "sha": `"abc"`,
	}
	run := func(change ...string) string {
		f := map[string]string{}
		for k, v := range good {
			f[k] = v
		}
		if len(change) == 2 {
			f[change[0]] = change[1]
		}
		return `{"id":` + f["id"] + `,"conclusion":` + f["conclusion"] + `,"event":` + f["event"] + `,"path":` + f["path"] +
			`,"head_sha":` + f["sha"] + `,"head_repository":{"full_name":` + f["head"] + `},"repository":{"full_name":` + f["repo"] + `}}`
	}
	pull := func(merge, merged, base string) string {
		return `[{"merge_commit_sha":"` + merge + `","merged_at":` + merged + `,"base":{"ref":"` + base + `"},"head":{"sha":"abc"}}]`
	}
	merged := pull("def", `"2026-01-01T00:00:00Z"`, "main")
	same := `{"sha":"` + blob + `"}`
	// "-" for pulls or ci is the good answer, "" is a gh that fails.
	for _, c := range []struct {
		name, artifacts, run, want, pulls, ci string
	}{
		{"green pull request", artifacts, run(), "7", "-", "-"},
		{"no artifact of this tree", `{"artifacts":[]}`, run(), "", "-", "-"},
		{"artifacts not readable", "", run(), "", "-", "-"},
		{"expired", `{"artifacts":[{"expired":true,"workflow_run":{"id":7}}]}`, run(), "", "-", "-"},
		{"run not readable", artifacts, "", "", "-", "-"},
		{"failed", artifacts, run("conclusion", `"failure"`), "", "-", "-"},
		{"still running", artifacts, run("conclusion", `null`), "", "-", "-"},
		{"a push", artifacts, run("event", `"push"`), "", "-", "-"},
		{"another workflow", artifacts, run("path", `".github/workflows/other.yml"`), "", "-", "-"},
		{"a fork", artifacts, run("head", `"bob/web"`), "", "-", "-"},
		{"a deleted fork", artifacts, run("head", `null`), "", "-", "-"},
		{"another repository", artifacts, run("repo", `"bob/web"`), "", "-", "-"},
		{"no pull request", artifacts, run(), "", `[]`, "-"},
		{"pull requests not readable", artifacts, run(), "", "", "-"},
		{"merged as another commit", artifacts, run(), "", pull("fed", `"2026-01-01T00:00:00Z"`, "main"), "-"},
		{"not merged", artifacts, run(), "", pull("def", "null", "main"), "-"},
		{"into another branch", artifacts, run(), "", pull("def", `"2026-01-01T00:00:00Z"`, "bob"), "-"},
		{"another ci.yml", artifacts, run(), "", "-", `{"sha":"0000"}`},
		{"ci.yml not readable", artifacts, run(), "", "-", ""},
		{"another head", artifacts, run("sha", `"fed"`), "", "-", "-"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.pulls == "-" {
				c.pulls = merged
			}
			if c.ci == "-" {
				c.ci = same
			}
			for name, content := range map[string]string{"artifacts": c.artifacts, "run-7": c.run, "pulls": c.pulls, "ci": c.ci} {
				os.Remove(filepath.Join(dir, name))
				if content != "" {
					write(name, content)
				}
			}
			cmd := exec.Command("sh", script)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GITHUB_REPOSITORY=ana/web", "GITHUB_SHA=def", "GH_FILES="+dir, "GH_TREE="+tree)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("it must never fail: %v", err)
			}
			if got := strings.TrimSpace(string(out)); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
