# 64-bit Pi 4 image in the emulator

`pi4_arm64.py` boots a bcm2711 (aarch64) image on the `raspi4b` machine that
[tools/raspi4](../../raspi4/README.md) builds. It reuses that suite's guest and
changes how the kernel starts: QEMU's Linux loader takes `kernel8.img` and the
device tree, with the image's own overlays applied.

## Which emulator

A 1.0 image needs an emulator built from commit 8e93a2334 or later. The 0.9
image needs an older binary, because the PCIe window of its device tree is
another one; the [build guide](../../../docs/build/building-firmware.md#raspberry-pi-4--400-64-bit-10)
has both windows. The default, `~/.cache/osi-os/raspi4/qemu-system-aarch64`, may
be the 0.9 binary. Name another one with `qemu=`.

`address_map.py` compares the two before every start. It asks the binary for its
address map (`info mtree`, processors stopped) and looks up the PCIe window and
each enabled device the emulator models in the device tree the guest gets. When
one differs, the launcher raises and names it, and no guest starts. To compare
by hand, inside a slot: `python3 address_map.py QEMU DTB`.

## Run a check

```sh
osi-heavy wait --contain --need-gib 10 --timeout 43200 --priority normal --label pi4-arm64-launcher -- \
    tools/go-image/pi4-arm64/run.sh "$WORK" \
    /usr/bin/python3 "$PWD/tools/go-image/pi4-arm64/check_launcher.py" "$IMAGE" "$WORK/launcher-1" "$QEMU"
```

`WORK` is an existing directory outside `/tmp`, and the only place the check
can write. `IMAGE` is the `.img` or `.img.gz` of OSI 1.0; it is only read.
`QEMU` is the emulator, with `dtmerge` and `fdtput` beside it. `run.sh` runs
inside the slot that `osi-heavy` gives it and takes none itself. It starts the
check in an empty network namespace and ends it after `CHECK_SECONDS` (1200).

Run a copy of the tools if you may edit them while a check runs.

## Write a check

```python
from pi4_arm64 import checked, guest, verify, wait_booted

with guest(run_directory, image, qemu=emulator) as vm:     # always reaped at the end
    vm.start()                               # returns at a root shell
    wait_booted(vm)                          # init scripts done, overlay ready
    verify(vm)                               # arm64, Pi 4, four cores, eth0
    code, output = vm.command('exit 7')      # exit code and standard output
    checked(vm, 'sync')                      # raises on a failing command
    vm.power_cut()                           # or vm.poweroff(), vm.reboot()
    vm.start()                               # the same disk again
```

On its first start an OSI image grows its storage and restarts once by itself.
Use `first_boot(vm)` from `gatelib.py` there instead of `vm.start()`.

Pass these to `guest()` when a check needs more hardware:

- `extra_args=[...]`: arguments added to the emulator at every boot.
- `side=[[command, argument], ...]`: processes started before the emulator at
  every boot and ended with it. Output is in `side-<boot>-<n>.log`.
- `dtparams=['spi=on']`: firmware settings the image's `config.txt` lacks.

`vm.radio` is the host end of the concentrator model's socket for the current
boot. `qemu-<boot>.serial` in the run directory holds each boot's console.

## Console

The launcher appends `console=ttyAMA0,115200`. That name exists only after the
image's `disable-bt` overlay is applied. Without it the wired port is
`ttyAMA1` and no prompt comes on the serial port. The prompt comes before the
init scripts run, so call `wait_booted()` before you rely on a service.

## Limits

The emulator starts at the kernel: EEPROM, VideoCore firmware, USB timing and
SD power loss need a board. A power cut here kills the emulator, so writes the
guest had handed to the card are kept. Pass `direct_io=True` to keep the host's
page cache out of it.

Host tests, without an emulator:
`python3 -m unittest discover -s tools/go-image/pi4-arm64`.
