.PHONY: test test-docker lint build

test:
	go test ./...

# Integration tests that need a Docker-API runtime.
test-docker:
	go test -tags docker ./...

lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "gofmt: files above need formatting"; exit 1; }
	go vet ./...

build:
	go build -o bin/idem ./cmd/idem
