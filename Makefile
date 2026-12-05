BINARY := starloft-server-agent

.PHONY: build test vet clean
build:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o $(BINARY) ./cmd/starloft-server-agent

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -f $(BINARY)
