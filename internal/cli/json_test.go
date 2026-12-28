package cli

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
)

// fields lists what a type looks like in JSON, a row for each field: its path,
// its type and whether it can be missing.
func fields(t reflect.Type, path string) (kind string, rows []string) {
	switch {
	case t == reflect.TypeFor[time.Time]():
		return "time", nil
	case t.Kind() == reflect.Pointer:
		return fields(t.Elem(), path)
	case t.Kind() == reflect.Slice:
		kind, rows = fields(t.Elem(), path+"[]")
		return "array of " + kind, rows
	case t.Kind() == reflect.Map:
		kind, rows = fields(t.Elem(), path+"{}")
		return "map of " + kind, rows
	case t.Kind() == reflect.String:
		return "string", nil
	case t.Kind() == reflect.Bool:
		return "boolean", nil
	case t.Kind() == reflect.Float64:
		return "number", nil
	case t.Kind() != reflect.Struct:
		return "integer", nil
	}
	for i := range t.NumField() {
		if !t.Field(i).IsExported() {
			continue
		}
		name, options, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		at := strings.TrimPrefix(path+"."+name, ".")
		kind, below := fields(t.Field(i).Type, at)
		missing := ""
		if options == "omitempty" || options == "omitzero" {
			missing = "yes"
		}
		rows = append(append(rows, "`"+at+"` | "+kind+" | "+missing), below...)
	}
	return "object", rows
}

// docs/json.md is the contract: a field that disappears, changes its type or is
// not described there fails here. Changing both is a new format: scripts and
// agents that read the old one break.
func TestJSONIsAsDocumented(t *testing.T) {
	doc := read(t, filepath.Join("..", "..", "docs", "json.md"))
	for title, typ := range map[string]reflect.Type{
		"## Job": reflect.TypeFor[api.JobView](), "## Error": reflect.TypeFor[api.Error](), "## Status": reflect.TypeFor[api.Status](),
		"## Doctor": reflect.TypeFor[diagnosis](), "## Version": reflect.TypeFor[versionInfo](),
		"## Accesses": reflect.TypeFor[api.TokenList](), "## Audit log": reflect.TypeFor[api.AuditLog](),
		"## Several jobs": reflect.TypeFor[api.JobList](),
	} {
		_, section, found := strings.Cut(doc, "\n"+title+"\n")
		if !found {
			t.Errorf("no section %q", title)
			continue
		}
		section, _, _ = strings.Cut(section, "\n## ")
		var documented []string
		for _, line := range lines(section) {
			if cells := strings.Split(line, "|"); len(cells) == 6 && strings.HasPrefix(line, "| `") {
				documented = append(documented, strings.TrimSpace(cells[1])+" | "+strings.TrimSpace(cells[2])+" | "+strings.TrimSpace(cells[3]))
			}
		}
		_, real := fields(typ, "")
		if title == "## Several jobs" { // each is as in "## Job", which is checked above
			real = slices.DeleteFunc(real, func(row string) bool { return strings.HasPrefix(row, "`jobs[].") })
		}
		for _, row := range real {
			if !slices.Contains(documented, row) {
				t.Errorf("%s: not documented like this: %s", title, row)
			}
		}
		for _, row := range documented {
			if !slices.Contains(real, row) {
				t.Errorf("%s: documented and not there: %s", title, row)
			}
		}
	}
}

// Every id of doctor is documented; TestJSONIsAsDocumented has the fields.
func TestDoctorJSONIsAsDocumented(t *testing.T) {
	doc := read(t, filepath.Join("..", "..", "docs", "json.md"))
	_, section, found := strings.Cut(doc, "\n## Doctor\n")
	if !found {
		t.Fatal("no section ## Doctor")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for _, id := range []string{"client.config", "client.coordinator", "client.fingerprint", "client.clock", "client.protocol",
		"client.access", "node.config", "node.registration", "node.service", "node.tools", "node.docker", "node.compose",
		"node.disk", "node.power", "node.sleep", "node.secrets", "project.file", "git"} {
		if !strings.Contains(section, "`"+id+"`") && !strings.Contains(section, "`*."+id[strings.Index(id, ".")+1:]+"`") {
			t.Errorf("id %s is not documented", id)
		}
	}
}
