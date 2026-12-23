package config

import (
	"slices"
	"testing"
)

// setup.inputs declares what the setup of the project reads without naming it.
func TestSetupInputs(t *testing.T) {
	p, s, err := loadText(t, "project: p\nsetup: { run: make deps, inputs: [deps/**, tools.txt] }\njobs:\n  t:\n    run: x\n  u:\n    run: x\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"deps/**", "tools.txt"}
	// They travel with every job, as the secrets of the project setup do.
	if !slices.Equal(p.SetupInputs, want) || !slices.Equal(p.Jobs["t"].ProjectSetupInputs, want) || !slices.Equal(p.Jobs["u"].ProjectSetupInputs, want) {
		t.Fatalf("%v, %v", p.SetupInputs, p.Jobs["t"].ProjectSetupInputs)
	}
	if errs := Validate(p, s, t.TempDir()); len(errs) > 0 {
		t.Fatal(errs)
	}
	for text, word := range map[string]string{
		"setup: { run: x, inputs: [\"../x\"] }\njobs:\n  t: { run: x }\n": "setup.inputs",
		"setup: { run: x, inputs: [\"/etc\"] }\njobs:\n  t: { run: x }\n": "setup.inputs",
		"jobs:\n  t:\n    run: x\n    setup: { run: x, inputs: [a] }\n":   "project setup",
	} {
		p, s, err := loadText(t, "project: p\n"+text)
		if err != nil {
			t.Fatal(err)
		}
		if errs := Validate(p, s, t.TempDir()); !errorsContain(errs, word) {
			t.Errorf("%s: %v", text, errs)
		}
	}
}
