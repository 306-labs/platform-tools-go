# Changelog

## Unreleased

### Builds
- `install.sh` installs the latest release on Linux and offers to link the tools as `adb` and `fastboot`.

## v0.1.0

### Builds
- Linux amd64 and arm64, Windows amd64.
- Each zip also holds static `mke2fs` and `make_f2fs`, built from upstream e2fsprogs and f2fs-tools with AOSP's libsparse so they write sparse images; `FSTOOLS-NOTICES.txt` names their sources and licenses.

### adbgo
- Client and server speaking the stock adb protocol.
- Devices over USB and TCP, with RSA key auth.
- Stock's `ADB_SERVER_SOCKET=tcp:[<host>:]<port>` picks the server but warns: it is deprecated and will be dropped. `-H` and `-P` override it.
- Wireless debugging over TLS for devices that already trust the key. Pairing is not built.
- `devices`, `connect`, `disconnect`, `shell`, `push`, `pull`, `ls`, `install`, `logcat`, `forward`, `reverse`, `wait`, `sideload`, `reboot`, `server`, `version` (also `--version`).

### fastbootgo
- Devices over USB and TCP.
- `FASTBOOT_DEVICE` picks the device, like stock; `devices` also lists it and `~/.fastboot/devices`.
- `devices`, `getvar`, `flash`, `erase`, `boot`, `update`, `flashall`, `fetch`, `logical`, `set-active`, `reboot`, `continue`, `oem`, `flashing`, `version` (also `--version`).
- `format` for ext4 and f2fs, using `mke2fs` / `make_f2fs` from next to the binary or `PATH`; only the written parts of the new filesystem are sent.
- `-w` formats userdata, cache and metadata after erasing them, like stock, and works on its own or before any command.
- `boot` and `flash:raw` build a boot image from a kernel, ramdisk, second stage and dtb, with stock's header options.
- With nothing on USB and no `-s`, the one device recorded by `connect` is used.
- `connect`, `disconnect`, `stage`, `get_staged`, `gsi`, `snapshot-update`, `wipe-super`.
- A command waits for its device to show up, like stock; `--wait-timeout` gives up on one that never does.
- `--set-active[=S]` / `-a[S]`, alone or with another command.
- Stock's `set_active`, `reboot-bootloader`, `reboot-recovery`, `reboot-fastboot` and `{create,delete,resize}-logical-partition` spellings work but warn: they are deprecated and will be dropped.
- Raw and sparse images, split to fit the bootloader's download limit.
- Logical partitions in fastbootd: create, resize, delete, and resize on flash.
- Whole-build flashing from a zip or directory, with `android-info.txt` checks and `--dry-run`.
