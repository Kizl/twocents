.PHONY: build test
build:
	go build -o bin/skill-issue ./cmd/skill-issue
test:
	go vet ./... && go test -race ./...
