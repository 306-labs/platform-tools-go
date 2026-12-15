#!/bin/sh
# Builds dist/<os>-<arch>/{adbgo,fastbootgo} for every release target.
set -eu
version=$1
for target in linux/amd64 linux/arm64 windows/amd64; do
	os=${target%/*} arch=${target#*/} ext=
	[ "$os" = windows ] && ext=.exe
	for tool in adbgo fastbootgo; do
		CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
			-ldflags "-s -w -X main.version=$version" \
			-o "dist/$os-$arch/$tool$ext" "./cmd/$tool"
	done
	# The filesystem tools from fstools.sh, when it has been run.
	if [ -d "fstools/$os-$arch" ]; then
		cp "fstools/$os-$arch"/* "dist/$os-$arch/"
	fi
done
