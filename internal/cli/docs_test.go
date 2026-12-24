package cli

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lorexoff/stormo/internal/config"
)

const repoRoot = "../.."

// documents returns every Markdown file of the repository, by its path from the
// root. The templates of init are not pages: they have places to fill.
func documents(t *testing.T) map[string]string {
	t.Helper()
	docs := map[string]string{}
	err := filepath.WalkDir(repoRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := filepath.ToSlash(strings.TrimPrefix(p, filepath.FromSlash(repoRoot+"/")))
		switch {
		case d.IsDir() && (strings.HasPrefix(d.Name(), ".") && p != repoRoot && d.Name() != ".github" || name == "bin" || name == "internal/cli/templates"):
			return filepath.SkipDir
		case !d.IsDir() && strings.HasSuffix(name, ".md"):
			docs[name] = read(t, p)
		}
		return nil
	})
	if err != nil || docs["README.md"] == "" {
		t.Fatalf("%d documents, %v", len(docs), err)
	}
	return docs
}

// block is a fenced block; info is what follows the fence, such as "yaml stormo.yaml".
type block struct{ info, text string }

// fences splits a page into its fenced blocks and the prose around them.
func fences(t *testing.T, name, page string) (blocks []block, prose string) {
	t.Helper()
	fence := ""
	for _, line := range lines(page) {
		text := strings.TrimSpace(line)
		switch {
		case fence == "" && strings.HasPrefix(text, "```"):
			fence = "```"
			blocks = append(blocks, block{info: strings.TrimSpace(strings.TrimLeft(text, "`"))})
		case fence != "" && text == fence:
			fence = ""
		case fence != "":
			blocks[len(blocks)-1].text += line + "\n"
		default:
			prose += line + "\n"
		}
	}
	if fence != "" {
		t.Errorf("%s: a block is not closed", name)
	}
	return blocks, prose
}

// checkProject does what "stormo validate" does with the configuration of a project.
func checkProject(t *testing.T, where, dir string) {
	t.Helper()
	p, s, err := config.Load(dir)
	if err != nil {
		t.Errorf("%s: %v", where, err)
		return
	}
	for _, err := range config.Validate(p, s, dir) {
		t.Errorf("%s: %v", where, err)
	}
}

// Every block marked "yaml stormo.yaml" is a whole file that stormo takes. One
// marked "yaml stormo.services.yml" goes with those of its page.
func TestDocumentedProjects(t *testing.T) {
	n := 0
	for name, page := range documents(t) {
		blocks, _ := fences(t, name, page)
		dir := t.TempDir()
		for _, b := range blocks {
			if b.info == "yaml stormo.services.yml" {
				write(t, filepath.Join(dir, config.ServicesFile), b.text, 0o600)
			}
		}
		for _, b := range blocks {
			if strings.Contains(b.text, "\njobs:") && b.info != "yaml stormo.yaml" && strings.HasPrefix(b.info, "yaml") {
				t.Errorf("%s: a block with jobs is not marked \"yaml stormo.yaml\", so nothing checks it", name)
			}
			if b.info == "yaml stormo.yaml" {
				n++
				write(t, filepath.Join(dir, config.ProjectFile), b.text, 0o600)
				checkProject(t, name, dir)
			}
		}
	}
	if n == 0 {
		t.Error("no stormo.yaml in the documents")
	}
	examples, _ := filepath.Glob(filepath.Join(repoRoot, "examples", "*", config.ProjectFile))
	if len(examples) < 4 {
		t.Errorf("%d examples", len(examples))
	}
	for _, file := range examples {
		checkProject(t, file, filepath.Dir(file))
	}
}

// yamlKeys lists the keys of a type of the configuration, each with its type as
// the documents call it.
func yamlKeys(t reflect.Type, path string, keys map[string]string) (kind string) {
	switch {
	case t.Kind() == reflect.Pointer:
		return yamlKeys(t.Elem(), path, keys)
	case t == reflect.TypeFor[time.Duration]():
		return "duration"
	case t == reflect.TypeFor[config.Setup]():
		yamlFields(t, path, keys)
		return "string or map"
	case t.Kind() == reflect.Slice:
		return "list of " + yamlKeys(t.Elem(), path+"[]", keys) + "s"
	case t.Kind() == reflect.Map:
		return "map of " + yamlKeys(t.Elem(), path+".<name>", keys) + "s"
	case t.Kind() == reflect.Struct:
		yamlFields(t, path, keys)
		return "map"
	case t.Kind() == reflect.Bool:
		return "boolean"
	}
	return map[reflect.Kind]string{reflect.String: "string", reflect.Int: "integer"}[t.Kind()]
}

func yamlFields(t reflect.Type, path string, keys map[string]string) {
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); name != "-" {
			at := strings.TrimPrefix(path+"."+name, ".")
			keys[at] = yamlKeys(t.Field(i).Type, at, keys)
		}
	}
}

// used lists the keys that a YAML text has, as yamlKeys writes them.
func used(n *yaml.Node, path string, keys map[string]string, found map[string]bool) {
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		if n.Kind == yaml.SequenceNode {
			path += "[]"
		}
		for _, c := range n.Content {
			used(c, path, keys, found)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			at := strings.TrimPrefix(path+"."+n.Content[i].Value, ".")
			if _, known := keys[at]; !known {
				at = path + ".<name>"
			}
			found[at] = true
			used(n.Content[i+1], at, keys, found)
		}
	}
}

// docs/configuration.md has a row for each key, with its type, and uses it in an
// example. A key that is added, removed or given another type fails here.
func TestEveryKeyIsDocumented(t *testing.T) {
	const name = "docs/configuration.md"
	page := documents(t)[name]
	documented := map[string]string{}
	for _, line := range lines(page) {
		if cells := strings.Split(line, " | "); len(cells) == 4 && strings.HasPrefix(line, "| `") {
			key := strings.Trim(cells[0], "| `")
			if documented[key] != "" {
				t.Errorf("%s has two rows", key)
			}
			documented[key] = cells[1]
		}
	}
	project, user := map[string]string{}, map[string]string{}
	yamlKeys(reflect.TypeFor[config.Project](), "", project)
	yamlKeys(reflect.TypeFor[userConfig](), "", user)
	inExample := map[string]bool{}
	blocks, _ := fences(t, name, page)
	for _, b := range blocks {
		keys := map[string]map[string]string{"yaml stormo.yaml": project, "yaml config.yaml": user}[b.info]
		if keys == nil {
			continue
		}
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(b.text), &doc); err != nil {
			t.Errorf("%s: %v", b.info, err)
		}
		used(&doc, "", keys, inExample)
	}
	for _, keys := range []map[string]string{project, user} {
		for key, kind := range keys {
			// The setup of a job has it only to be told that it belongs elsewhere.
			if key == "jobs.<name>.setup.inputs" {
				continue // with a row it would be documented and not there
			}
			if documented[key] != kind {
				t.Errorf("%s: want a row for `%s` with type %q, it has %q", name, key, kind, documented[key])
			}
			if !inExample[key] {
				t.Errorf("%s: no example uses %s", name, key)
			}
			delete(documented, key)
		}
	}
	for key := range documented {
		t.Errorf("%s: %s is documented and not there", name, key)
	}
}

var (
	inlineCode = regexp.MustCompile("`([^`]+)`")
	// invocation is stormo where a shell line starts a command, with its words up
	// to what ends them.
	invocation = regexp.MustCompile(`(?:^|[;&|(]\s*|\bsudo |\w=\S* )stormo((?:\s+[^\s;&|<>()]+)*)`)
	optionName = regexp.MustCompile(`^--[a-z]`)
)

// commandLines returns what a page gives a reader to type.
func commandLines(t *testing.T, name, page string) []string {
	blocks, prose := fences(t, name, page)
	var out []string
	for _, b := range blocks {
		for _, line := range lines(strings.ReplaceAll(b.text, "\\\n", " ")) {
			line = strings.TrimSpace(line)
			switch b.info {
			case "sh":
				out = append(out, line)
			case "console": // the rest is output
				if command, ok := strings.CutPrefix(line, "$ "); ok {
					out = append(out, command)
				}
			}
		}
	}
	// By paragraph: code can go on in the next line, and a stray quote ends there.
	for _, text := range strings.Split(prose, "\n\n") {
		for _, m := range inlineCode.FindAllStringSubmatch(strings.Join(strings.Fields(text), " "), -1) {
			out = append(out, m[1])
		}
	}
	return out
}

// unknownWords returns what the words after "stormo" name that does not exist.
func unknownWords(words []string) (unknown []string) {
	if len(words) == 0 || strings.HasPrefix(words[0], "-") {
		return nil // the program itself, or its help
	}
	name, rest := words[0], words[1:]
	if len(rest) > 0 && commands[name+" "+rest[0]].run != nil {
		name, rest = name+" "+rest[0], rest[1:]
	}
	usage := commands[name].usage
	if usage == "" {
		// "node enroll|drain", or the group alone.
		for _, verb := range strings.Split(strings.Join(rest[:min(1, len(rest))], ""), "|") {
			if (name != "node" && name != "token") || verb != "" && commands[name+" "+verb].run == nil {
				return []string{"command " + strings.Join(words, " ")}
			}
		}
		return nil
	}
	if name == "service" && len(rest) > 0 {
		if !slices.Contains([]string{"install", "restart", "uninstall", "status"}, rest[0]) {
			unknown = append(unknown, "command service "+rest[0])
		}
		if len(rest) > 1 { // what follows -- is for that program
			usage += commands[rest[1]].usage
		}
	}
	for _, word := range rest {
		option, _, _ := strings.Cut(word, "=")
		if optionName.MatchString(option) && option != "--help" && !hasOption(usage, option) {
			unknown = append(unknown, "option "+option+" of "+name)
		}
	}
	return unknown
}

func hasOption(usage, option string) bool {
	return slices.Contains(regexp.MustCompile(`--[a-z-]+`).FindAllString(usage, -1), option)
}

// Every command and option of stormo that a page names exists. An option in the
// text alone is one of stormo: those of other programs go with their command.
func TestDocumentedCommands(t *testing.T) {
	every := ""
	for _, c := range commands {
		every += " " + c.usage
	}
	n := 0
	for name, page := range documents(t) {
		for _, line := range commandLines(t, name, page) {
			for _, m := range invocation.FindAllStringSubmatch(line, -1) {
				n++
				for _, unknown := range unknownWords(strings.Fields(m[1])) {
					t.Errorf("%s: %q: there is no %s", name, line, unknown)
				}
			}
			if option, _, _ := strings.Cut(strings.TrimSpace(line), " "); optionName.MatchString(option) && !hasOption(every, option) {
				t.Errorf("%s: there is no option %s", name, option)
			}
		}
	}
	if n < 50 {
		t.Errorf("only %d commands found in the documents", n)
	}
}

// The check above finds what is wrong, in each of the places it looks at.
func TestDocumentedCommandsAreRead(t *testing.T) {
	for line, want := range map[string]int{
		"stormo run test --failed":                              0,
		"stormo runn test":                                      1,
		"stormo run test --fail":                                1,
		"cd x && stormo wait 1 --detach":                        1,
		"STORMO_HOME=/x stormo status --brief":                  0,
		"stormo node enrol n1":                                  1,
		"stormo node drain|resume":                              0,
		"stormo service install agent -- --max-jobs 2":          0,
		"stormo service install agent -- --listen :1":           1,
		"stormo service start agent":                            1,
		"stormo server backup x --with-files":                   0,
		"stormo server --with-files":                            1,
		"stormo token create ana --role user < x; stormo audti": 1,
	} {
		got := 0
		for _, m := range invocation.FindAllStringSubmatch(line, -1) {
			got += len(unknownWords(strings.Fields(m[1])))
		}
		if got != want {
			t.Errorf("%s: %d unknown, want %d", line, got, want)
		}
	}
}

var (
	link    = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	heading = regexp.MustCompile(`(?m)^#+ (.+)$`)
	dropped = regexp.MustCompile(`[^\p{L}\p{N} _-]`)
)

// anchor is what GitHub calls a heading.
func anchor(title string) string {
	return strings.ReplaceAll(dropped.ReplaceAllString(strings.ToLower(title), ""), " ", "-")
}

// A link to a file or a heading of the repository leads there.
func TestDocumentedLinks(t *testing.T) {
	docs := documents(t)
	for name, page := range docs {
		_, prose := fences(t, name, page)
		for _, m := range link.FindAllStringSubmatch(prose, -1) {
			file, title, _ := strings.Cut(m[1], "#")
			if strings.Contains(file, "://") {
				continue
			}
			target := name
			if file != "" {
				target = filepath.ToSlash(filepath.Join(filepath.Dir(name), file))
			}
			if _, err := os.Stat(filepath.Join(repoRoot, target)); err != nil {
				t.Errorf("%s: %s leads nowhere", name, m[1])
				continue
			}
			if title == "" {
				continue
			}
			_, prose := fences(t, target, docs[target])
			if !slices.ContainsFunc(heading.FindAllStringSubmatch(prose, -1), func(h []string) bool { return anchor(h[1]) == title }) {
				t.Errorf("%s: %s has no such heading", name, m[1])
			}
		}
	}
}
