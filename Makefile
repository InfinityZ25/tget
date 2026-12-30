# Without cgo the build is faster and the binary has no dependencies.
export CGO_ENABLED = 0

build:
	go build -o bin/tget .

install:
	go install .

test:
	CGO_ENABLED=1 go test -race ./...

.PHONY: build install test
