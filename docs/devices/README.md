# OSI OS field devices catalog

This catalog maps all 9 supported `devices.type_id` values (`database/seed-blank.sql` lines 101-104) to their ChirpStack applications, shipped codecs, and documentation across `osi-os`, then indexes all 11 guides inside `docs/devices/`. To add a new device type, follow [docs/architecture/adding-a-device-type.md](../architecture/adding-a-device-type.md) (see [ADR 2026-05-28](../adr/2026-05-28-static-device-plugin-registry.md)).

## Supported field devices

`scripts/chirpstack-bootstrap.js` provisions 3 ChirpStack applications (`OSI Sensors`, `OSI Actuators`, `OSI Field Tester`) and 10 device profiles (`STREGA_VALVE` has separate Gen1 and Gen2 profiles). All codecs live under `conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/` and mirror byte-for-byte to `bcm2709`.

| Device type (`type_id`) | Default ChirpStack app | Shipped codec(s) | Primary docs and contracts |
|---|---|---|---|
| `KIWI_SENSOR` | `OSI Sensors` | `tektelic_agriculture_decoder.js` | [unified-soil-tension.md](../operations/unified-soil-tension.md), [matric-potential/v1.md](../contracts/matric-potential/v1.md), [swt-water-status/README.md](../contracts/swt-water-status/README.md) |
| `TEKTELIC_CLOVER` | `OSI Sensors` | `tektelic_agriculture_decoder.js` | [vwc-display/README.md](../contracts/vwc-display/README.md); profile codec repair preserves existing settings (`#842`) |
| `DRAGINO_LSN50` | `OSI Sensors` | `dragino_lsn50_decoder.js`, `dragino_lsn50_im6_decoder.js` | [chameleon-integration.md](../chameleon-integration.md), [chameleon-reference.md](../hardware/chameleon-reference.md), [lsn50-chameleon-i2c-architecture-analysis.md](../hardware/lsn50-chameleon-i2c-architecture-analysis.md), [lsn50-chameleon-i2c-integration-review-2026-08-17.md](../hardware/lsn50-chameleon-i2c-integration-review-2026-08-17.md), [watermark-field-qualification.md](../operations/watermark-field-qualification.md), [watermark-cloud-parity.md](../sync/watermark-cloud-parity.md), [chameleon-calibration.md](../sync/chameleon-calibration.md), [lsn50-writer-cutover-runbook.md](../operations/lsn50-writer-cutover-runbook.md) |
| `DRAGINO_SDI12` | `OSI Sensors` | `dragino_sdi12_decoder.js` | [dragino-sdi12.md](dragino-sdi12.md) and the 10 SDI-12 / Tensiomark guides indexed below; [sentek-dragino-sdi12-commissioning-2026-08-31.md](../operations/sentek-dragino-sdi12-commissioning-2026-08-31.md) |
| `SENSECAP_S2120` | `OSI Sensors` | `sensecap_s2120_decoder.js` | [per-zone-weather-source-design.md](../architecture/per-zone-weather-source-design.md), [repo-file-locations.md](../architecture/repo-file-locations.md) (weather station hours) |
| `AQUASCOPE_LORAIN` | `OSI Sensors` | `aquascope_lorain_decoder.js` | [rainfall/lorain.md](../contracts/rainfall/lorain.md), [rainfall/rain-resolution-policy.md](../contracts/rainfall/rain-resolution-policy.md), [rainfall/zone-day-projection.md](../contracts/rainfall/zone-day-projection.md). Do not commit the Aqua-Scope AppKey. |
| `STREGA_VALVE` | `OSI Actuators` | `strega_gen1_decoder.js`, `strega_gen2_decoder.js` | [valve-command/v1.md](../contracts/valve-command/v1.md), [conditional-irrigation.md](../operations/conditional-irrigation.md), [timed-valve-control-research-brief.md](../ux/timed-valve-control-research-brief.md), `docs/hardware/strega-codecs/` |
| `MILESIGHT_UC512` | `OSI Actuators` | `milesight_uc512_decoder.js` | [valve-command/v1.md](../contracts/valve-command/v1.md) (two-channel valve controller with pulse counters and pipe pressure) |
| `RAK10701_FIELD_TESTER` | `OSI Field Tester` | Radio metadata capture (`osi-radio-helper`) | [radio-observations/v1.md](../contracts/radio-observations/v1.md); requires `osi-server.cloud.radio_capture_enabled=1` |

## Guides inside `docs/devices/`

All 11 Markdown guides currently stored under `docs/devices/` cover Dragino SDI-12 soil probes (Sentek EnviroSCAN/TriSCAN, Delta-T PR2/4 and PR2/6, METER TEROS 11/12, ecoTech Tensiomark, HSTI HydraScout), offline preview tooling, and protocol audits.

### Node guide and offline preview tooling

| Document | Purpose |
|---|---|
| [dragino-sdi12.md](dragino-sdi12.md) | Primary reference for `DRAGINO_SDI12` (SDI-12-LB and SDI-12-LS hardware, saved probe layouts, LoRaWAN payloads, and configuration) |
| [sdi12-offline-preview.md](sdi12-offline-preview.md) | Resolving proposed SDI-12 sensor profiles and decoding synthetic FPort 2 uplinks without hardware |
| [sdi12-converter-preview.md](sdi12-converter-preview.md) | Inspecting raw Dragino SDI-12 wrapper bytes and command-slot boundaries offline |
| [sdi12-protocol-preview.md](sdi12-protocol-preview.md) | Verifying SDI-12 addressed `M`/`C` exchanges, numeric replies, CRCs, and response capacity offline |
| [sdi12-recipe-preview.md](sdi12-recipe-preview.md) | Generating addressed discovery/readback command plans for PR2/4, PR2/6, TEROS 11/12, and Tensiomark variant 1 |
| [sdi12-bench-capture.md](sdi12-bench-capture.md) | Preparing, capturing, and replaying SDI-12 bench evidence records before connecting hardware |
| [sdi12-transport-lab.md](sdi12-transport-lab.md) | Comparing the shipped SDI-12 decoder and segment assembler against candidate transport fixes |

### Protocol audits and unit investigations

| Document | Supporting evidence files | Purpose |
|---|---|---|
| [sdi12-protocol-audit/README.md](sdi12-protocol-audit/README.md) | `sdi12-protocol-audit/{calculations,hydrascout.evidence,pr2.evidence,tensiomark.evidence,teros.evidence}.json` | Document-based protocol audit for PR2/4, PR2/6, TEROS 11/12, Tensiomark, and HydraScout |
| [sdi12-protocol-audit/RECONCILIATION.md](sdi12-protocol-audit/RECONCILIATION.md) | Same directory | Audit intake review distinguishing verified parser/recipe guarantees from unproven assumptions |
| [sdi12-external-research-prompt.md](sdi12-external-research-prompt.md) | None | Prompt template used to gather independent SDI-12 datasheet evidence |
| [tensiomark-output-units-investigation.md](tensiomark-output-units-investigation.md) | None | Investigation of default pF and selectable mbar output modes on Tensiomark probes |

## Codec verification commands

Run these local verifiers (enforced in `.github/workflows/codecs.yml`) when editing any device decoder or calibration helper:

```bash
node scripts/verify-codec-robustness.js
node scripts/verify-tektelic-agriculture-codec.js
node scripts/verify-lsn50-chameleon-codec.js
node scripts/verify-lsn50-watermark-codec.js
node scripts/verify-sdi12-codec.js
node scripts/verify-s2120-codec.js
node scripts/verify-lorain-codec.js
node scripts/verify-strega-gen1.js
```
