.PHONY: format check test race build release clean

format:
	gofmt -w main.go main_test.go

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
