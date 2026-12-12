#!/usr/bin/env python3
"""Check the shipped resize command on a fresh sparse copy of a Pi MBR."""

import argparse
import os
import struct
import subprocess
import tempfile
from pathlib import Path


SECTOR_SIZE = 512
DISK_SECTORS = 16 * 1024**3 // SECTOR_SIZE
ID = slice(440, 444)
BOOT_CODE = slice(0, 440)
MBR_MAGIC = b"\x55\xaa"


def partition(mbr, index):
    entry = 446 + index * 16
    start, count = struct.unpack_from("<II", mbr, entry + 8)
    return mbr[entry], mbr[entry + 4], start, count


def disk_id(mbr):
    return f"{int.from_bytes(mbr[ID], 'little'):08x}"


def read_mbr(path):
    with path.open("rb") as disk:
        return disk.read(SECTOR_SIZE)


def validate_factory(mbr):
    if len(mbr) != SECTOR_SIZE or mbr[510:] != MBR_MAGIC or not any(mbr[ID]):
        raise ValueError("expected a 512-byte DOS MBR with a nonzero disk ID")
    if any(mbr[BOOT_CODE]) or any(mbr[478:510]):
        raise ValueError("expected zero boot code and two primary partitions")
    _, boot_type, boot_start, boot_count = partition(mbr, 0)
    _, root_type, root_start, root_count = partition(mbr, 1)
    if not (
        boot_type in (0x0b, 0x0c)
        and root_type == 0x83
        and 0 < boot_start and 0 < boot_count and 0 < root_count
        and boot_start + boot_count <= root_start
        and root_start + root_count < DISK_SECTORS
    ):
        raise ValueError("expected an expandable Raspberry Pi partition layout")


def resize_case(root, name, before, command):
    disk = root / f"{name}.img"
    with disk.open("xb") as output:
        output.write(before)
        output.truncate(DISK_SECTORS * SECTOR_SIZE)
    result = subprocess.run(
        [*command, str(disk), "--align", "optimal", "---pretend-input-tty", "resizepart", "2", "100%"],
        input=b"yes\n",
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        env={**os.environ, "LC_ALL": "C"},
        timeout=45,
        check=False,
    )
    if result.returncode:
        print(result.stdout.decode(errors="replace"))
        raise ValueError(f"{name}: parted exited {result.returncode}")
    after = read_mbr(disk)
    _, _, start, count = partition(after, 1)
    print(f"{name}: disk ID {disk_id(before)} -> {disk_id(after)}, p2 {start}+{count}={start+count}")
    return [
        label for label, passed in (
            ("disk ID", after[ID] == before[ID]),
            ("boot code", after[BOOT_CODE] == before[BOOT_CODE]),
            ("boot partition", partition(after, 0) == partition(before, 0)),
            ("root partition identity", partition(after, 1)[:3] == partition(before, 1)[:3]),
            ("root partition fills disk", start + count == DISK_SECTORS),
            ("unused entries and signature", after[478:] == before[478:]),
        ) if not passed
    ]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mbr", type=Path)
    parser.add_argument("parted", nargs=argparse.REMAINDER, help="Parted command and any emulator prefix")
    args = parser.parse_args()
    command = args.parted
    if command[:1] == ["--"]:
        command = command[1:]
    if not command:
        parser.error("supply a Parted command after the factory MBR")
    try:
        with args.mbr.open("rb") as source:
            mbr = source.read(SECTOR_SIZE + 1)
        validate_factory(mbr)
        with tempfile.TemporaryDirectory(prefix="osi-partuuid-oracle-") as scratch:
            root = Path(scratch)
            control = bytes([0xfa]) + mbr[1:]
            failed = False
            for name, before in (("zero-boot-code", mbr), ("existing-boot-code", control)):
                differences = resize_case(root, name, before, command)
                if differences:
                    print(f"{name}: FAIL {', '.join(differences)}")
                    failed = True
                else:
                    print(f"{name}: PASS")
            return int(failed)
    except (OSError, ValueError, subprocess.TimeoutExpired, struct.error) as error:
        print(f"oracle could not complete: {error}")
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
