.PHONY: build build-all test clean

build:
	CGO_ENABLED=0 go build -ldflags="-s -w" -o muxsocks .

build-all:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o dist/muxsocks.exe .
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o dist/muxsocks-linux-amd64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o dist/muxsocks-linux-arm64 .

test:
	go test -v ./...

clean:
	rm -rf dist muxsocks muxsocks.exe
