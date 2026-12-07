.PHONY: test test-docker soak lint build

test:
	go test ./...

# Integration tests that need a Docker-API runtime.
test-docker:
	go test -tags docker ./...

# Soak test: a synthetic heavy job under real host load. It spins the host's CPUs for up to 90 minutes: run it by
# hand, with no other idem run active, after the owner says yes (see the top of internal/app/soak_test.go).
soak:
	go test -tags soak -run Soak -timeout 90m -v ./internal/app/

lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "gofmt: files above need formatting"; exit 1; }
	go vet ./...

build:
	go build -o bin/idem ./cmd/idem
