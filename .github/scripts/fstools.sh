#!/bin/sh
# Cross-builds mke2fs and make_f2fs for every release target into
# fstools/<os>-<arch>/, where build.sh picks them up. Runs in a Debian
# container so CI uses the compilers the recipe was tested with.
set -eu
cd "$(dirname "$0")/../.."
docker run --rm -v "$PWD":/work -w /work -e JOBS debian:trixie-slim sh -euc '
	apt-get update -qq
	DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
		ca-certificates curl xz-utils build-essential autoconf automake libtool pkgconf \
		gcc-aarch64-linux-gnu g++-aarch64-linux-gnu mingw-w64 >/dev/null
	for t in x86_64-linux-gnu:linux-amd64 aarch64-linux-gnu:linux-arm64 x86_64-w64-mingw32:windows-amd64; do
		echo "building mke2fs and make_f2fs for ${t#*:}"
		SRC=/tmp/src WORK=/tmp/build .github/scripts/build-fstools.sh "${t%:*}" "fstools/${t#*:}"
	done
	# The point of these builds: sparse output, which distro builds refuse.
	cd /tmp
	/work/fstools/linux-amd64/mke2fs -q -F -t ext4 -b 4096 -E android_sparse -O uninit_bg e.img 2048
	/work/fstools/linux-amd64/make_f2fs -q -S 67108864 -g android f.img >/dev/null
	for f in e.img f.img; do
		[ "$(od -A n -t x1 -N 4 $f | tr -d " ")" = 3aff26ed ] || { echo "$f is not a sparse image"; exit 1; }
	done
	chown -R '"$(id -u):$(id -g)"' /work/fstools
'
