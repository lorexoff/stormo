package config

import (
	"os"
	"strings"
	"testing"
)

const sharded = `project: p
jobs:
  web:
    shards: 4
    needs: { os: [linux] }
    env: { A: b }
    suite: { type: junit, reports: [r.xml], run: "x --shard=$STORMO_SHARD/${STORMO_SHARDS}" }
`

// Each way in which the parts would not be all the tests of the job is refused.
func TestShardsRefused(t *testing.T) {
	if got := check(t, sharded); got != "" {
		t.Fatal(got)
	}
	with := func(old, new string) string { return strings.Replace(sharded, old, new, 1) }
	long := strings.Repeat("w", 57)
	for name, c := range map[string]struct{ text, want string }{
		"one":            {with("shards: 4", "shards: 1"), "from 2 to 20"},
		"zero":           {with("shards: 4", "shards: 0"), "from 2 to 20"},
		"many":           {with("shards: 4", "shards: 21"), "from 2 to 20"},
		"no suite":       {with("suite: { type: junit, reports: [r.xml], run:", "run:  #"), "need a suite"},
		"no shard":       {with("$STORMO_SHARD/", "1/"), "every part would run the same tests"},
		"no count":       {with("/${STORMO_SHARDS}", "/4"), "every part would run the same tests"},
		"only the count": {with("$STORMO_SHARD/", "$STORMO_SHARDS/"), "every part would run the same tests"},
		"by hand":        {with("$STORMO_SHARD/${STORMO_SHARDS}", "1/${STORMO_SHARDS} --out=$STORMO_SHARD.xml"), "the same number"},
		"no os":          {with("needs: { os: [linux] }", "needs: {}"), "one system"},
		"two os":         {with("os: [linux]", "os: [linux, macos]"), "one system"},
		"pnpm": {with(`type: junit, reports: [r.xml], run: "x --shard=$STORMO_SHARD/${STORMO_SHARDS}"`,
			`type: pnpm-packages, filter: ["./*"]`), "use a junit suite"},
		"required": {with("type: junit,", "type: junit, require_executed: [{ field: file, match: a }],"), "a job of their own"},
		"local":    {with("os: [linux]", "os: [linux], location: local"), "location: local"},
		"env":      {with("A: b", "STORMO_SHARD: \"1\""), "STORMO_SHARD is set by Stormo"},
		"env n":    {with("A: b", "STORMO_SHARDS: \"4\""), "STORMO_SHARDS is set by Stormo"},
		"rerun":    {with("reports: [r.xml],", "reports: [r.xml], rerun: \"x {{files}} $STORMO_SHARD\","), "suite.rerun"},
		"long":     {with("  web:", "  "+long+":"), "56"},
		"taken":    {sharded + "  web.3of4: { run: x }\n", "web.3of4"},
	} {
		if got := check(t, c.text); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	for _, text := range []string{sharded + "  web.3of5: { run: x }\n", with("  web:", "  "+long[:56]+":"), with("shards: 4", "shards: 20")} {
		if got := check(t, text); got != "" {
			t.Errorf("%q: %s", text, got)
		}
	}
}

func TestParts(t *testing.T) {
	p, _, err := loadText(t, sharded+"  lint: { run: x }\n")
	if err != nil {
		t.Fatal(err)
	}
	if names, jobs := Parts("lint", p.Jobs["lint"]); names != nil || jobs != nil {
		t.Error("lint has parts", names)
	}
	names, jobs := Parts("web", p.Jobs["web"])
	if strings.Join(names, " ") != "web.1of4 web.2of4 web.3of4 web.4of4" || len(jobs) != 4 {
		t.Fatal(names)
	}
	for i, j := range jobs {
		base, n, of, ok := PartOf(names[i], j.Env)
		if !ok || base != "web" || n != i+1 || of != 4 || j.Env["A"] != "b" || j.Shards != nil {
			t.Error(names[i], base, n, of, ok, j.Env)
		}
		// What the coordinator checks again.
		one := Project{Name: p.Name, Jobs: map[string]Job{names[i]: j}}
		if errs := Validate(&one, &Services{}, os.DevNull); len(errs) > 0 {
			t.Error(errs)
		}
	}
	if len(p.Jobs["web"].Env) != 1 {
		t.Error("the parts wrote in the env of the job", p.Jobs["web"].Env)
	}
	env := map[string]string{ShardVar: "2", ShardsVar: "4"}
	if _, _, _, ok := PartOf("web.2of4", env); !ok {
		t.Error("web.2of4 is a part")
	}
	for _, name := range []string{"web.1of4", "web.2of5", "web", "web.02of4", ".2of4", "web.2of4x"} {
		if _, _, _, ok := PartOf(name, env); ok {
			t.Error(name, "is no part with", env)
		}
	}
	if _, _, _, ok := PartOf("web.2of4", nil); ok {
		t.Error("a name alone makes no part")
	}
	for _, c := range [][2]string{{"5", "4"}, {"0", "4"}, {"1", "1"}, {"1", "21"}} {
		name := "web." + c[0] + "of" + c[1]
		if _, _, _, ok := PartOf(name, map[string]string{ShardVar: c[0], ShardsVar: c[1]}); ok {
			t.Error(name, "is no part")
		}
	}
}
