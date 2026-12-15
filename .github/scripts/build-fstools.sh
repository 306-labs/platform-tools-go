#!/bin/sh
# Builds the static mke2fs and make_f2fs that fastbootgo's format looks for
# next to itself. Distro builds of both cannot write Android sparse images;
# these can: upstream e2fsprogs and f2fs-tools carry the code, switched on by
# linking AOSP's libsparse.
# usage: build-fstools.sh <host-triplet> <out-dir>, with <host-triplet>-gcc on PATH
set -eu
host=$1 out=$(mkdir -p "$2" && cd "$2" && pwd)
jobs=${JOBS:-4}

E2FSPROGS=1.47.2
F2FS_TOOLS=1.16.0
ZLIB=1.3.1
AOSP=platform-tools-34.0.4

e2fsprogs_url=https://mirrors.edge.kernel.org/pub/linux/kernel/people/tytso/e2fsprogs/v$E2FSPROGS/e2fsprogs-$E2FSPROGS.tar.xz
f2fs_tools_url=https://git.kernel.org/pub/scm/linux/kernel/git/jaegeuk/f2fs-tools.git/snapshot/f2fs-tools-$F2FS_TOOLS.tar.gz
zlib_url=https://github.com/madler/zlib/releases/download/v$ZLIB/zlib-$ZLIB.tar.gz
libsparse_url=https://android.googlesource.com/platform/system/core/+archive/refs/tags/$AOSP/libsparse.tar.gz
libbase_url=https://android.googlesource.com/platform/system/libbase/+archive/refs/tags/$AOSP.tar.gz

src=${SRC:-$PWD/fstools-src} work=${WORK:-$PWD/fstools-build}/$host
mkdir -p "$src" && rm -rf "$work" && mkdir -p "$work"
fetch() { # name url strip-components [sha256]
	[ -d "$src/$1" ] && return
	curl -sfL --retry 3 -o "$src/$1.tar" "$2"
	if [ -n "${4:-}" ]; then
		echo "$4  $src/$1.tar" | sha256sum -c - >/dev/null
	fi
	mkdir -p "$src/$1.tmp"
	tar xf "$src/$1.tar" -C "$src/$1.tmp" --strip-components="$3"
	rm "$src/$1.tar"
	mv "$src/$1.tmp" "$src/$1"
}
fetch e2fsprogs "$e2fsprogs_url" 1 08242e64ca0e8194d9c1caad49762b19209a06318199b63ce74ae4ef2d74e63c
fetch f2fs-tools "$f2fs_tools_url" 1 208c7a07e95383fbd7b466b5681590789dcb41f41bf197369c41a95383b57c5e
fetch zlib "$zlib_url" 1 9a93b2b7dfdac77ceba5a558a580e74667dd6fede4585b91eefb60f03b72df23
# googlesource makes these archives on request: no top directory, and no
# stable checksum to pin. The tag is the pin.
fetch libsparse "$libsparse_url" 0
fetch libbase "$libbase_url" 0

CC=$host-gcc CXX=$host-g++ AR=$host-ar RANLIB=$host-ranlib STRIP=$host-strip
# libf2fs.c redefines wchar_t before including windows.h, which GCC 14 rejects
# in inline functions nothing calls.
case $host in
*mingw*) win=1 exe=.exe f2fs_cflags=-Wno-incompatible-pointer-types ;;
*) win= exe= f2fs_cflags= ;;
esac
pfx=$work/prefix
mkdir -p "$pfx/lib" "$pfx/include"

# zlib
cp -r "$src/zlib" "$work/zlib" && cd "$work/zlib"
if [ -n "$win" ]; then
	make -s -j"$jobs" -f win32/Makefile.gcc PREFIX="$host-" libz.a >/dev/null
else
	CC=$CC AR=$AR RANLIB=$RANLIB CFLAGS=-O2 ./configure --static >/dev/null
	make -s -j"$jobs" libz.a >/dev/null
fi
cp libz.a "$pfx/lib/" && cp zlib.h zconf.h "$pfx/include/"

# libsparse, with the two libbase files it uses
mkdir -p "$work/sparse" && cd "$work/sparse"
for f in "$src"/libsparse/backed_block.cpp "$src"/libsparse/output_file.cpp "$src"/libsparse/sparse.cpp \
	"$src"/libsparse/sparse_crc32.cpp "$src"/libsparse/sparse_err.cpp "$src"/libsparse/sparse_read.cpp \
	"$src"/libbase/stringprintf.cpp "$src"/libbase/mapped_file.cpp; do
	$CXX -std=gnu++20 -O2 -w -D_FILE_OFFSET_BITS=64 -D_LARGEFILE64_SOURCE \
		-I"$src/libsparse/include" -I"$src/libbase/include" -I"$pfx/include" -c "$f" -o "$(basename "$f" .cpp).o"
done
$AR rcs "$pfx/lib/libsparse.a" ./*.o
cp -r "$src/libsparse/include/sparse" "$pfx/include/"
sparse_libs="-lsparse -lz -lstdc++ -lm"

# mke2fs
mkdir -p "$work/e2fsprogs" && cd "$work/e2fsprogs"
"$src/e2fsprogs/configure" -q --host="$host" --enable-libuuid --enable-libblkid --disable-nls \
	--disable-fuse2fs --disable-debugfs --disable-imager --disable-resizer --disable-defrag --disable-uuidd --without-libarchive \
	CFLAGS="-O2 -w -DENABLE_LIBSPARSE -I$pfx/include" LDFLAGS="-static -L$pfx/lib" LIBS="$sparse_libs" >/dev/null
make -s subs >/dev/null
# Not "make libs": lib/ss does not build for Windows, and mke2fs does not use it.
for d in lib/et lib/e2p lib/uuid lib/blkid lib/ext2fs lib/support; do
	make -s -j"$jobs" -C $d >/dev/null
done
make -s -j"$jobs" -C misc mke2fs mke2fs.conf >/dev/null
cp "misc/mke2fs$exe" "$out/" && cp misc/mke2fs.conf "$out/"
cp lib/libuuid.a "$pfx/lib/" && mkdir -p "$pfx/include/uuid" && cp lib/uuid/uuid.h "$pfx/include/uuid/"

# make_f2fs
cp -r "$src/f2fs-tools" "$work/f2fs-tools" && cd "$work/f2fs-tools"
./autogen.sh >/dev/null 2>&1
./configure -q --host="$host" --disable-shared --enable-static --without-selinux --without-blkid \
	ac_cv_func_lseek64=yes CFLAGS="-O2 -w -D_LARGEFILE64_SOURCE $f2fs_cflags" CPPFLAGS="-I$pfx/include" \
	LDFLAGS="-L$pfx/lib" LIBS="$sparse_libs" >/dev/null
make -s -j"$jobs" -C lib LDFLAGS="-all-static -L$pfx/lib" >/dev/null
make -s -j"$jobs" -C mkfs LDFLAGS="-all-static -L$pfx/lib" >/dev/null
cp "mkfs/mkfs.f2fs$exe" "$out/make_f2fs$exe"

$STRIP "$out/mke2fs$exe" "$out/make_f2fs$exe"

# mke2fs and make_f2fs are GPL, so the zip has to say where their source is.
{
	cat <<EOT
mke2fs and make_f2fs in this directory are not part of platform-tools-go.
They are unmodified builds of the sources below, statically linked, shipped
so that fastbootgo's format and -w work without other software installed.
The build recipe is .github/scripts/build-fstools.sh in
https://github.com/306-labs/platform-tools-go at the release's tag.

mke2fs      e2fsprogs $E2FSPROGS (GPL-2.0, libraries LGPL-2.0 and others; see NOTICE below)
            $e2fsprogs_url
make_f2fs   f2fs-tools $F2FS_TOOLS (GPL-2.0, library dual GPL-2.0 / LGPL-2.1)
            $f2fs_tools_url
libsparse   AOSP system/core at $AOSP (Apache-2.0)
            $libsparse_url
libbase     AOSP system/libbase at $AOSP (Apache-2.0), two files
            $libbase_url
zlib        $ZLIB (zlib license)
            $zlib_url
EOT
	for f in e2fsprogs/NOTICE f2fs-tools/COPYING zlib/LICENSE libbase/NOTICE; do
		printf '\n\n======== %s ========\n\n' "$f"
		cat "$src/$f"
	done
} >"$out/FSTOOLS-NOTICES.txt"
