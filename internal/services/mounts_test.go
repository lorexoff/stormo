package services

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
)

// What a service could write must go with the job, and a name of
// a container cannot be shared by two jobs.
func TestServicesCannotReachTheDataOfTheUser(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	for _, d := range []string{"init", "sub"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "init"), filepath.Join(dir, "sub", "init")); err != nil {
		t.Fatal(err)
	}
	const file = `x-stormo: {provides: {}}
services:
  db:
    image: x
    container_name: dev-db
    volumes_from: ["container:dev-db"]
    volumes:
      - pg:/data
      - "./init:/init"
      - type: bind
        source: ./linked
        target: /linked
  cache: &cache
    volumes: ["./init:/init"]
  other: *cache
volumes:
  pg:
    driver_opts: {type: none, o: bind, device: /home/u/pgdata}
`
	if err := os.WriteFile(filepath.Join(dir, "x.yml"), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	service := func(name, body string) string { return `{"services":{"` + name + `":{` + body + `}}}` }
	bind := func(source, target, rest string) string {
		return `"volumes":[{"type":"bind","source":"` + source + `","target":"` + target + `"` + rest + `}]`
	}
	const ro = `,"read_only":true,"bind":{"create_host_path":true}`
	for name, c := range map[string]struct {
		config string
		want   []string // none: accepted
	}{
		"container name":         {service("db", `"container_name":"dev-db"`), []string{"line 5:", "service db", "container_name"}},
		"volumes of a container": {service("db", `"volumes_from":["cache","container:dev-db:ro"]`), []string{"line 6:", "service db", "container:dev-db", "named volume"}},
		"writable":               {service("db", bind(dir+"/init", "/init", "")), []string{"line 9:", "service db", "init", ":ro", "named volume"}},
		"writable, one line":     {service("cache", bind(dir+"/init", "/init", "")), []string{"line 14:", ":ro"}},
		"writable, by alias":     {service("other", bind(dir+"/init", "/init", "")), []string{"line 14:", ":ro"}},
		"writable outside":       {service("db", bind("/home/u/pgdata", "/var/lib/data", "")), []string{"line 7:", "/home/u/pgdata", "named volume"}},
		"outside":                {service("db", bind(outside, "/linked", ro)), []string{"line 10:", outside, "outside the project", "named volume"}},
		"above":                  {service("db", bind(dir+"/../data", "/data", ro)), []string{"line 8:", "named volume"}},
		"link to the outside":    {service("db", bind(dir+"/linked", "/linked", ro)), []string{"line 10:", "linked", "outside the project"}},
		"not there":              {service("db", bind(dir+"/none", "/init", ro)), []string{"line 9:", "none", "does not exist"}},
		"not in the file":        {service("included", bind(dir+"/init", "/init", "")), []string{config.ServicesFile + ": ", "service included", ":ro"}},
		"driver options":         {`{"volumes":{"pg":{"name":"` + named(t, dir, "1") + `_pg","driver_opts":{"o":"bind"}}}}`, []string{"line 18:", "volume pg", "driver_opts"}},

		"read-only":           {service("db", bind(dir+"/init", "/init", ro)), nil},
		"read-only, a link":   {service("db", bind(dir+"/sub/init", "/init", ro)), nil},
		"the whole project":   {service("db", bind(dir, "/src", ro)), nil},
		"named and temporary": {`{"services":{"db":{"volumes":[{"type":"volume","source":"pg","target":"/data"},{"type":"tmpfs","target":"/tmp"}],"volumes_from":["cache"]}},"volumes":{"pg":{"name":"` + named(t, dir, "1") + `_pg"}}}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			calls := recordDocker(t, map[string]string{"config": c.config})
			_, err := Up(t.Context(), dir, "1", dir, &config.Services{Compose: "x.yml"}, []string{"db"}, nil)
			if c.want == nil {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted")
			}
			if _, ok := err.(*RuleError); !ok { //nolint:errorlint // refuse returns it as it is
				t.Errorf("a %T, not a mistake of the project", err)
			}
			for _, want := range append(c.want, config.ServicesFile) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q lacks %q", err, want)
				}
			}
			if got := calls(); len(got) != 1 {
				t.Errorf("docker calls %q", got)
			}
		})
	}
}
