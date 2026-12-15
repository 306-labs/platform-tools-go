# adbgo and fastbootgo

A reimplementation of Android's platform-tools in Go.

- `adbgo` is an adb client and server. It speaks the stock adb protocol, with its own command line.
- `fastbootgo` talks to bootloaders over the fastboot protocol.

Runs on Linux and Windows, over USB and TCP. No libusb or cgo: USB goes
through usbfs on Linux and WinUSB on Windows.

On Windows the device needs the same driver stock adb uses (Google USB Driver,
or the WinUSB driver Windows installs for recent devices).

## Install

Each release has one zip per platform (Linux amd64, Linux arm64, Windows
amd64) holding `adbgo` and `fastbootgo`. Builds of every commit and pull
request are attached to their Actions run in the same layout; binaries from
those need `chmod +x` on Linux.

Or build from source, with the Go version named in `go.mod`:

```
go build -o bin/ ./cmd/...
```

## Use

```
adbgo devices
adbgo shell getprop ro.product.model
adbgo pull /system/build.prop
adbgo sideload update.zip
adbgo install app.apk
adbgo forward 8080
adbgo logcat --app com.example.app

fastbootgo devices
fastbootgo getvar all
fastbootgo flash boot boot.img
fastbootgo update --dry-run image.zip
fastbootgo update image.zip
```

`adbgo help` and `fastbootgo help` list every command.

`adbgo` starts its server on first use. The server listens on port 5037, the
same as stock adb, and claims USB devices, so the two cannot run at once. Stop
stock adb first (`adb kill-server`), or give adbgo its own port with `-P`.

## Status

### Confirmed

Tested on a Pixel 5 over USB: adbgo in recovery, fastbootgo in the bootloader.

| Tool | Feature |
| --- | --- |
| adbgo | USB device detection, attach and detach |
| adbgo | `devices` |
| adbgo | `shell`, including stdin, stderr and exit codes |
| adbgo | `pull` |
| adbgo | `sideload` |
| adbgo | `server start`, `stop`, `run` |
| fastbootgo | USB transport |
| fastbootgo | `flash` of a raw image to the active slot |
| fastbootgo | `reboot bootloader` |

### Unconfirmed

| Tool | Feature | Tested against |
| --- | --- | --- |
| adbgo | `push` | emulator |
| adbgo | `ls` | emulator |
| adbgo | `connect`, `disconnect` (TCP) | emulator |
| adbgo | RSA key auth | emulator |
| adbgo | Interactive `shell` | emulator |
| adbgo | `reboot` | fake device |
| adbgo | `forward`, `reverse`, `wait` | fake device, with adbgo and stock adb as client |
| adbgo | `install`, `logcat` | fake device |
| adbgo | Wireless debugging (TLS) to a device that already trusts this computer's key | fake device |
| fastbootgo | `devices` | nothing |
| fastbootgo | `getvar`, `erase`, `boot`, `set-active`, `continue`, `oem`, `flashing` | fake bootloader, TCP |
| fastbootgo | `flash --slot`, other `reboot` targets | fake bootloader, TCP |
| fastbootgo | `--set-active[=S]`, `-a[S]` | fake bootloader, TCP |
| fastbootgo | `connect`, `disconnect`, `stage`, `get_staged`, `gsi`, `snapshot-update`, `wipe-super` | fake fastbootd, TCP |
| fastbootgo | `format` (ext4, f2fs) with distro `mke2fs` / `mkfs.f2fs` | fake bootloader, TCP; result passes `e2fsck` / `fsck.f2fs` |
| fastbootgo | `-w` alone, before a command and on `update` / `flashall`: erase, then format | fake bootloader, TCP |
| fastbootgo | `boot` and `flash:raw` from a kernel and ramdisk, header versions 0 to 4 | fake bootloader, TCP; images byte-identical to stock fastboot's |
| fastbootgo | Deprecated stock spellings: `set_active`, `reboot-bootloader`, `reboot-recovery`, `reboot-fastboot`, `{create,delete,resize}-logical-partition` | fake bootloader and fastbootd, TCP |
| fastbootgo | Waiting for a device that is not there yet | fake bootloader, TCP; USB untested |
| fastbootgo | Sparse image splitting | fake bootloader, TCP |
| fastbootgo | `fetch`, `logical`, resizing a logical partition on flash | fake fastbootd, TCP; same commands as stock fastboot |
| fastbootgo | `update`, `flashall` | fake device, TCP; same commands as stock fastboot 34.0.4 |
| both | Everything on Windows, USB included | nothing; it only compiles |

### Not built

- adbgo: wireless pairing (`pair`), finding devices on the network (mDNS)
- fastbootgo: building a full super image on the host (so `wipe-super` needs fastbootd), UDP
- macOS

## Reporting

If something works or fails on your device, open an issue with the report
template. Verification reports move features from unconfirmed to confirmed.

## Changes

See [CHANGELOG.md](CHANGELOG.md).

## License

[Beerware](LICENSE).
