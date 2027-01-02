BINARY := starloft-server-agent
VERSION ?= 1.3.0
VERSION_PKG := github.com/starloft/starloft-server-agent/internal/buildinfo

.PHONY: build test vet clean
build:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w -X $(VERSION_PKG).Version=$(VERSION)" -o $(BINARY) ./cmd/starloft-server-agent

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -f $(BINARY)
