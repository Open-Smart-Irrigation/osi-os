# Move a 0.9 gateway to a new 1.0 card

`card_import.py` reads the powered-off card of an OSI OS 0.9 gateway and writes a
new OSI OS 1.0 card with its farm, radio and network data. It runs as root on an
offline Linux computer with Python 3.11 or later.

**No host is qualified for this yet.** The tests use synthetic files. Do not use
the tool on the card of a real gateway before a trial on spare cards and a host
approval are recorded.

**This revision accepts no target image.** The release team has yet to verify
a complete image and its matching computer program. A checksum you supply
cannot authorize a different build.

## Approving an image

Use the tool and its release file from the same reviewed checkout. Anyone
who can edit that file can change which builds the tool accepts.

Only the maintainer of the gateway software may add an image, with a second
maintainer's agreement, after the image passes its release checks. Record the source revision and hashes for the
image, installed guards, gateway program and matching host checker. Verify
that the same build includes the startup guards, copy check, hold and
confirmation, command age check, replay protection after a forced sync and
permanent refusal of commands for unknown devices.

Test the exact host checker against each unsafe watering case on a staged
farm. Verify on the image that a damaged copy or missing overlay stops
startup, that the radio stays silent and that a 24-hour hold blocks local
and cloud watering. Keep the results with the release review. Replace the
empty-list test in the same commit that adds the first approved pair.

## Before you start

- Clear the valve programs and stop the services on the running 0.9 gateway
  first. The tool refuses a card with watering work left on it.
- Use a write-blocked reader for the old card and turn automount off. Leave
  both cards in place throughout. Use a Linux host with disk sequence numbers
  and keep the source image in a private folder.
- Once a replacement has been confirmed, never reuse the old card for another
  transfer. The valves may now hold programs missing from the old copy.
- Install `e2fsck` and `mkfs.ext4`. A card with an F2FS overlay also needs
  `fsck.f2fs` and the F2FS kernel module.
- Decompress the 1.0 image for the board: `bcm2712` for a Pi 5, `bcm2711` for a Pi 4.
- Get `osi-edge` of the same 1.0 release, built for this computer.
- Keep room for one image of the old card, one of the new image, and the data.

## Run

```sh
scripts/card-import/card_import.py \
    --source /dev/sdX --source-image /path/old-card.img \
    --target /dev/sdY --target-image /path/osi-1.0.img --target-image-sha256 HASH \
    --osi-edge /path/osi-edge --osi-edge-sha256 HASH \
    --work /path/new-private-folder
```

Check the destination twice. The tool erases `--target`. It refuses a card
with an OSI partition layout and a SquashFS signature. Other cards can still
contain valuable data. If you intend to reuse an OSI card, verify your backup
and erase the card first with a separate command. There is no override.

`--work` must not exist yet.

| Option | When |
|---|---|
| `--board-mac 00AABB` | The hostname and Wi-Fi name no longer show the last six digits of the `eth0` MAC |
| `--ack-loracloud ID` | The old card has a LoraCloud integration. ChirpStack in 1.0 deletes it. Repeat for each application |
| `--valve-exceptions FILE` | A valve could not be cleared and an approved `water_shut` exception exists. JSON list in the form of the import manifest |

Exit code 0 means the card passed the host checks. It still needs a boot test. Exit code 1 prints
one line, `OSI_IMPORT REFUSED <code>`; do not use the new card. The reason is in
`report.txt` in the work folder. That file can name devices and networks, so keep
it private. After a refusal or a stop, start again with a new work folder. An
existing image of the old card is used again if it still equals the card.

## What it does

1. It proves that both cards are whole, unused disks and sets the old one read-only.
2. It matches the uncompressed image and the computer program to one reviewed
   entry in `accepted-release.json`. It checks the startup guards and the
   gateway program in the image against the hashes in that entry.
3. It images the old card and works on copies of that image. The old card is never
   mounted.
4. It checks the release, ChirpStack, the saved IDs and the network settings, and
   stages the files for the new card.
5. `osi-edge provision check-copy` checks the staged files. Up to here the new card
   is unchanged.
6. It erases sector 0 of the new card, writes the image, the two hold files, the
   data and, last of the data, the manifest.
7. It reads the card back, runs `check-copy` on it, and compares the old card with
   its image again.
8. It writes sector 0. Before this step the card has no partition table.

`accepted-release.json` names the one 0.9 release that is accepted. Before 0.9 is
published under another commit, compare the schema and `flows.json` again and
update that file.

The radio settings are copied as they are, with one exception. On the Dragino PG1302,
the Seeed WM1302 and the Waveshare SX1302 HAT, 0.9 ignored a switched-on GPS. 1.0
would use it, so the import switches it off and says so in the report.
Concentratord 4.4.8 and 4.7.2 were compared: every other board that knows GPS in 1.0 and
existed in 0.9 already obeyed the setting there.

An auth key for Tailscale is never copied. A saved Tailscale state is, so the old
and the new card must never run at the same time.

## Tests

```sh
python3 scripts/card-import/test_card_import.py
```

They need no root, device, mount or network. The `Host` class, which calls
`mount`, `losetup`, `blockdev` and the file system tools, is replaced in the tests
and is unproven until a trial on spare cards.
