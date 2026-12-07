.PHONY: test test-docker soak lint build

test:
	go test ./...

# Integration tests that need a Docker-API runtime. Skipped tests are listed at the end with their reasons: a test
# that skips (no Docker, a Docker VM too small) did not pass. IDEM_DOCKER_REQUIRE=1 makes any skip fail the target.
# The whole log is printed when a test fails. TestReplayRealLog is left out: it runs only on a metrics file given to it.
test-docker:
	@log=$$(mktemp); go test -tags docker -v -skip '^TestReplayRealLog$$' ./... >"$$log" 2>&1; status=$$?; \
	if [ $$status -ne 0 ]; then cat "$$log"; else grep -E '^(ok|FAIL|\?) ' "$$log"; fi; \
	if grep -qE '^ *--- SKIP' "$$log"; then \
		echo; echo "SKIPPED (these did not pass):"; grep -B1 -E '^ *--- SKIP' "$$log" | grep -v '^--$$'; \
		case "$$IDEM_DOCKER_REQUIRE" in 1|true) echo "IDEM_DOCKER_REQUIRE is set: a skip fails"; status=1 ;; esac; \
	fi; \
	rm -f "$$log"; exit $$status

# Soak test: a synthetic heavy job under real host load. It spins the host's CPUs for up to 90 minutes: run it by
# hand, with no other idem run active, after the owner says yes (see the top of internal/app/soak_test.go).
soak:
	go test -tags soak -run Soak -timeout 90m -v ./internal/app/

lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "gofmt: files above need formatting"; exit 1; }
	go vet ./...

build:
	go build -o bin/idem ./cmd/idem
