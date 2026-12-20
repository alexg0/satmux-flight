VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test vet linux
build:
	@mkdir -p bin
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/satmux-flight ./cmd/satmux-flight

# The relay that runs on Fly is this same program built for Linux.
linux:
	@mkdir -p bin
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/satmux-flight-linux-amd64 ./cmd/satmux-flight

vet:
	go vet ./...

test:
	go test -race ./...
