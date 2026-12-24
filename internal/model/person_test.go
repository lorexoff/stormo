package model

import "testing"

func TestCovers(t *testing.T) {
	for _, c := range []struct {
		name, access string
		want         bool
	}{
		{"ana", "ana", true}, {"ana", "ana.agent", true}, {"ana", "ana.2", true}, {"ana.mac", "ana.mac", true},
		{"ana.agent", "ana", false}, {"ana.mac", "ana.agent", false}, {"ana", "ana-2", false}, {"ana", "anna", false},
		{"web.ana", "web.bob", false}, {"ana", "", false}, {"ana", "local", false},
	} {
		if got := Covers(c.name, c.access); got != c.want {
			t.Errorf("Covers(%q, %q) = %v", c.name, c.access, got)
		}
	}
}

func TestWorkspaceName(t *testing.T) {
	for submitter, want := range map[string]string{"ana": "web@ana", "ana.agent": "web@ana", "ana.2": "web@ana", "bob": "web@bob", LocalAccess: "web", "": "web"} {
		if got := WorkspaceName("web", submitter); got != want {
			t.Errorf("%q: %s, want %s", submitter, got, want)
		}
	}
}

func TestWidens(t *testing.T) {
	ana, agent, both := []string{"ana"}, []string{"ana.agent"}, []string{"ana", "bob"}
	for _, c := range []struct {
		from, to []string
		want     bool
	}{
		{nil, nil, false}, {nil, ana, false}, {ana, ana, false}, {both, ana, false}, {both, []string{"bob", "ana"}, false},
		{ana, agent, false}, // ana covers it
		{agent, ana, true}, {ana, both, true}, {ana, []string{"bob"}, true}, {ana, nil, true}, {ana, []string{}, true},
	} {
		if got := Widens(c.from, c.to); got != c.want {
			t.Errorf("Widens(%q, %q) = %v", c.from, c.to, got)
		}
	}
}
