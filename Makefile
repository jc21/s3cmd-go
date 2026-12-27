.PHONY: build test vet clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o s3cmd ./cmd/s3cmd

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -f s3cmd
