package config

import "testing"

func TestVariableInEnvAndSecretsIsRefused(t *testing.T) {
	p, s := load(t)
	j := Job{Run: "x", Weight: WeightLight, Env: map[string]string{"A": "1", "B": "2"}, Secrets: []string{"B", "C"}, SetupSecrets: []string{"A", "B"}}
	p.Jobs = map[string]Job{"test": j}
	errs := Validate(p, s, t.TempDir())
	if len(errs) != 2 || !errorsContain(errs, "job test: A is in both env and secrets") || !errorsContain(errs, "job test: B is in both env and secrets") {
		t.Fatalf("got %v", errs)
	}
}

func TestValidSecretName(t *testing.T) {
	for name, want := range map[string]bool{"A": true, "_A1": true, "NPM_TOKEN": true, "": false, "1A": false, "a": false, "A-B": false, "A B": false, "A\n": false} {
		if got := ValidSecretName(name); got != want {
			t.Errorf("%q: got %v", name, got)
		}
	}
}
