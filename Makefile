.PHONY: build test
build:
	go build -o bin/twocents ./cmd/twocents
test:
	go vet ./... && go test -race ./...
