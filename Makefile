.PHONY: test integration lint heavy vendor check

# Unit tests: no Docker, no network (the real client against the in-memory Telegram of pkg/tglite/tglitetest).
test:
	go test -race ./...

# The Mongo store suite and the marker test over Mongo, in a throwaway mongo:8.0 container (Docker).
integration:
	go test -race -tags integration ./...

lint:
	golangci-lint run --build-tags integration ./...

# The heavy tests of the nested module heavy/ (gotd's generated tg: about 6 GB of RAM to compile); never in CI.
heavy:
	go -C heavy test ./...

# Refresh vendor/ after a dependency change.
vendor:
	go mod tidy
	go mod vendor

# The hub's full module check: static rules, docker build, a sandboxed run and the conformance suite.
# FAMILY_HUB is a family-hub checkout at the pinned commit or later.
check:
	go -C $(FAMILY_HUB) run ./cmd/hubctl module check $(CURDIR)
