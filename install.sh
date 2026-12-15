#!/bin/sh
# Installs adbgo and fastbootgo for the current user on Linux.
#
#   curl -fsSL https://raw.githubusercontent.com/306-labs/platform-tools-go/main/install.sh | sh
#
# Options: -y / -n answer the adb/fastboot symlink question without asking.
# Environment: VERSION (a tag such as v0.1.0; default the latest release),
#   INSTALL_DIR (default ~/.local/share/platform-tools-go), BIN_DIR (default ~/.local/bin).
set -eu

repo=306-labs/platform-tools-go
install_dir=${INSTALL_DIR:-$HOME/.local/share/platform-tools-go}
bin_dir=${BIN_DIR:-$HOME/.local/bin}
stock=ask
for arg; do
	case $arg in
	-y) stock=yes ;;
	-n) stock=no ;;
	*)
		echo "usage: install.sh [-y|-n]" >&2
		exit 2
		;;
	esac
done

die() {
	echo "install.sh: $*" >&2
	exit 1
}

[ "$(uname -s)" = Linux ] || die "this script is for Linux; see the README for other systems"
case $(uname -m) in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "no build for $(uname -m); only x86_64 and arm64" ;;
esac
for tool in unzip sha256sum; do
	command -v "$tool" >/dev/null || die "$tool is needed and not installed"
done
if command -v curl >/dev/null; then
	fetch() { curl -fsSL -o "$2" "$1"; }
elif command -v wget >/dev/null; then
	fetch() { wget -q -O "$2" "$1"; }
else
	die "curl or wget is needed and neither is installed"
fi

zip=platform-tools-go-linux-$arch.zip
if [ -n "${VERSION:-}" ]; then
	base=https://github.com/$repo/releases/download/$VERSION
else
	base=https://github.com/$repo/releases/latest/download
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
echo "downloading $zip"
fetch "$base/$zip" "$tmp/$zip" || die "could not download $base/$zip"
fetch "$base/SHA256SUMS" "$tmp/SHA256SUMS" || die "could not download $base/SHA256SUMS"
(cd "$tmp" && grep " $zip\$" SHA256SUMS | sha256sum -c - >/dev/null) || die "$zip does not match SHA256SUMS"

# Everything stays in one directory: fastbootgo looks for mke2fs and make_f2fs
# next to itself, and those must not land on PATH ahead of the system's own.
mkdir -p "$install_dir" "$bin_dir"
unzip -q -o "$tmp/$zip" -d "$install_dir"
chmod +x "$install_dir/adbgo" "$install_dir/fastbootgo" "$install_dir/mke2fs" "$install_dir/make_f2fs" 2>/dev/null || true
ln -sf "$install_dir/adbgo" "$bin_dir/adbgo"
ln -sf "$install_dir/fastbootgo" "$bin_dir/fastbootgo"
echo "installed $("$install_dir/fastbootgo" --version) and $("$install_dir/adbgo" --version)"
echo "  files in $install_dir"
echo "  adbgo and fastbootgo linked in $bin_dir"

if [ "$stock" = ask ]; then
	stock=no
	# Piped from curl, stdin is the script, so the question goes to the terminal.
	if (: </dev/tty) 2>/dev/null; then
		printf 'Also link them as adb and fastboot in %s? [y/N] ' "$bin_dir" >/dev/tty
		read -r answer </dev/tty || answer=
		case $answer in [yY] | [yY][eE][sS]) stock=yes ;; esac
	else
		echo "no terminal to ask on: not linking as adb and fastboot (run again with -y to do so)"
	fi
fi
linked=
if [ "$stock" = yes ]; then
	for pair in adb:adbgo fastboot:fastbootgo; do
		name=${pair%:*} target=$install_dir/${pair#*:}
		# Only ever replace a link, never somebody's real adb.
		if [ -e "$bin_dir/$name" ] && [ ! -L "$bin_dir/$name" ]; then
			echo "  $bin_dir/$name exists and is not a link: left alone"
			continue
		fi
		ln -sf "$target" "$bin_dir/$name"
		linked="$linked $name"
		echo "  $name linked to ${pair#*:}"
	done
fi

case :$PATH: in
*:"$bin_dir":*) ;;
*) echo "$bin_dir is not on your PATH; add it to use the commands by name" ;;
esac
for name in $linked; do
	found=$(command -v "$name" 2>/dev/null || true)
	if [ -n "$found" ] && [ "$found" != "$bin_dir/$name" ]; then
		echo "note: $found comes first on your PATH, so \"$name\" still runs that one"
	fi
done
