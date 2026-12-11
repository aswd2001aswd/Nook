build:
	go build -trimpath -ldflags "-s -w" -o nook .

# cross-compile for common home servers
dist:
	GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/nook-linux-amd64 .
	GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o dist/nook-linux-arm64 .
