STATICCHECK := honnef.co/go/tools/cmd/staticcheck@v0.8.2
GOLANGCI := github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.11.0

.PHONY: check test test-race test-sim bench build

# CI runs the parts of test side by side.
PKGS := ./...

check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go vet ./...
	go run $(STATICCHECK) ./...
	go run $(GOLANGCI) run ./...
	go run $(GOVULNCHECK) ./...

# The simulation runs again without -race: there it covers many more sequences.
test: test-race test-sim

test-race:
	go test -race $(PKGS)

test-sim:
	go test ./internal/sim

# About a minute: what a user waits for, over a simulated network. Not in test.
bench:
	go test -run '^$$' -bench BenchmarkRun -benchtime 1x ./test/e2e

build:
	CGO_ENABLED=0 go build -trimpath -o bin/stormo ./cmd/stormo
