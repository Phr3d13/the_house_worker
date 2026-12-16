.PHONY: format check test race build release clean

format:
	find . -type f -name '*.go' -not -path './vendor/*' -print0 | xargs -0 gofmt -w

check:
	bash scripts/check.sh

test:
	go test ./...

race:
	go test -race ./...

build:
	bash scripts/build-all.sh

release:
	bash scripts/release.sh

clean:
	rm -rf dist
