# OSI OS documentation hub

This hub indexes every active documentation surface in `osi-os`. For binding agent and contributor safety rules (host access gate, live-deploy safety, schema change control, verification commands), read [AGENTS.md](../AGENTS.md) and the [engineering playbook](engineering-playbook.md) first. If any reference doc disagrees with [AGENTS.md](../AGENTS.md), `AGENTS.md` wins.

## Primary documentation areas

| Area | Hub | Scope |
|---|---|---|
| Architecture | [architecture/README.md](architecture/README.md) | Edge runtime, SQLite stores (`farming.db` and `radio.db`), `osi-lib` modules, `osi-identityd`, atomic payloads, system maps, refactor program, Option B status |
| Operations and field runbooks | [operations/README.md](operations/README.md) | Offline and tunnel deploys, damaged DB recovery, ChirpStack backup/restore, diagnostics, timezone cutover, field verification records |
| Contracts and sync schemas | [contracts/README.md](contracts/README.md) | Cross-repo sync schemas, edge/cloud authority v1, valve commands, conditional irrigation, agronomy, rainfall, matric potential, golden vectors |
| Devices and hardware | [devices/README.md](devices/README.md) | All 9 supported field device types, shipped codecs, SDI-12 guides and protocol audits, Chameleon and STREGA hardware docs |

## Core playbooks, manifests, and release process

These root-level documents govern engineering workflow, release cutting, channel definitions, and third-party licensing.

| Document | Purpose |
|---|---|
| [engineering-playbook.md](engineering-playbook.md) | Standard and risk-class working loops, verification gates, and PR definition of done |
| [versioning-workflow.md](versioning-workflow.md) | Release branch creation, version bumping, `deploy.sh` SHA-256 pins, and tagging |
| [release/contract-order-v0.8.1-to-main-2026-11-09.md](release/contract-order-v0.8.1-to-main-2026-11-09.md) | Required edge/cloud sync-contract deploy order from v0.8.1 to `main` |
| [channel-manifest.md](channel-manifest.md) | Canonical sensor measurement channel manifest shared with `osi-server` |
| [chameleon-integration.md](chameleon-integration.md) | End-to-end VIA Chameleon sensor integration, calibration lookup, and persistence notes |
| [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) | Third-party software attributions and vendored library notices |

## Architecture decision records (ADRs)

| Date | Record | Decision |
|---|---|---|
| 2026-05-28 | [adr/2026-05-28-static-device-plugin-registry.md](adr/2026-05-28-static-device-plugin-registry.md) | Keep manual device-type checklist rather than building a runtime plugin registry |
| 2026-06-30 | [adr/2026-06-30-schema-and-contract-ownership.md](adr/2026-06-30-schema-and-contract-ownership.md) | Ordered edge SQLite migrations (`lib/osi-migrate`) + independent cloud Flyway + versioned sync contracts; Option B boot-cutover trigger conditions |
| 2026-07-19 | [adr/2026-07-19-scoped-multiuser-access-model.md](adr/2026-07-19-scoped-multiuser-access-model.md) | Scoped multi-user access model on edge gateways |

## Sync and API references

Pair these edge-side references with [contracts/README.md](contracts/README.md) when modifying sync payloads, gateway identity, or device calibration parity.

| Document | Purpose |
|---|---|
| [api/sync-endpoints.md](api/sync-endpoints.md) | Sync REST endpoints, MQTT telemetry topics, and gateway telemetry payloads |
| [sync/gateway-identity-convergence.md](sync/gateway-identity-convergence.md) | Live gateway EUI convergence across concentrator, UCI (`osi-gateway-identity.sh`), and `osi-identityd` |
| [sync/chameleon-calibration.md](sync/chameleon-calibration.md) | Global Chameleon calibration table distribution and edge cache behavior |
| [sync/watermark-cloud-parity.md](sync/watermark-cloud-parity.md) | Edge-side WATERMARK calibration and conversion parity with `osi-server` |
| `sync/history-hash-v1-fixtures.json` | Canonical history-hash v1 test fixtures checked by `scripts/verify-history-hash-fixtures.js` |

## Build, emulator acceptance, and development

| Document | Purpose |
|---|---|
| [build/building-firmware.md](build/building-firmware.md) | Docker + OpenWrt 24.10 firmware build steps for `bcm2712` (Pi 5) and `bcm2709` (Pi 4/400/3/2) |
| [build/rpi5-full-osi-image.md](build/rpi5-full-osi-image.md) | Release image build gates, Chameleon calibration seed caveats, asset naming, and build pitfalls |
| [build/raspi5-emulator-acceptance.md](build/raspi5-emulator-acceptance.md) | Raspberry Pi 5 QEMU/emulator candidate acceptance checklist |
| [build/raspi4-emulator-acceptance.md](build/raspi4-emulator-acceptance.md) | Raspberry Pi 4 candidate acceptance checklist |
| [development/dendro-provider-control.md](development/dendro-provider-control.md) | Operator gate separating stored dendrometer provider observations from irrigation control |
| [development/function-sandbox-check.md](development/function-sandbox-check.md) | Node-RED function-node sandbox identifier verifier (`scripts/verify-flows-sandbox.js`) |
| [agents/cross-harness-skills.md](agents/cross-harness-skills.md) | Shared `.claude/skills/` and `.agents/skills` symlink layout across agent harnesses |
| [agents/typescript-rule-overlays.md](agents/typescript-rule-overlays.md) | Using `architect.yaml` and `RULES.yaml` overlays for `web/react-gui` TypeScript work |
| [agents/workflow-prompts.md](agents/workflow-prompts.md) | Reusable prompt templates for engineering workflows |

## Hardware, UX, localization, and website assets

| Area | Documents | Scope |
|---|---|---|
| Hardware references | [hardware/chameleon-reference.md](hardware/chameleon-reference.md), [hardware/lsn50-chameleon-i2c-architecture-analysis.md](hardware/lsn50-chameleon-i2c-architecture-analysis.md), [hardware/lsn50-chameleon-i2c-integration-review-2026-08-17.md](hardware/lsn50-chameleon-i2c-integration-review-2026-08-17.md), `hardware/strega-codecs/` | VIA Chameleon I2C/LoRaWAN protocol references and upstream STREGA Gen1/Gen2 codec scripts |
| T-Watch Ultra decision package | [twatch-ultra/README.md](twatch-ultra/README.md) (indexes chapters 01-06) and [twatch-ultra/07-screen-review-2026-09-03.md](twatch-ultra/07-screen-review-2026-09-03.md) | Hardware feasibility, roadmap, MVP design, backlog, and screen review for OSI Surveyor |
| UX research and history redesign | [ux/history-data-visualization-gap-analysis.md](ux/history-data-visualization-gap-analysis.md), [ux/history-data-visualization-redesign-spec.md](ux/history-data-visualization-redesign-spec.md), [ux/history-data-visualization-implementation-trace.md](ux/history-data-visualization-implementation-trace.md), [ux/timed-valve-control-research-brief.md](ux/timed-valve-control-research-brief.md) | Mobile/desktop history chart redesign specifications, implementation trace, and timed valve control UX brief |
| Localization | [i18n/pending-luganda-translations.md](i18n/pending-luganda-translations.md) | Pending human-reviewed Luganda (`lg`) GUI translations |
| Public simulator embed | [website/osi-os-demo-page.md](website/osi-os-demo-page.md), `website/osi-os-demo-embed.html`, `website/osi-os-demo-plugin.php` | Public website demo page copy and WordPress/HTML embed assets |
| Journal catalog asset | `journal/catalog.json` | Field Journal catalog JSON governed by [contracts/journal-catalog/README.md](contracts/journal-catalog/README.md) |

## Historical plans and specs archive (`docs/superpowers/`)

The [plans and specs index](superpowers/README.md) explains which records stay in the repository. At `6d694eff` the directory held 189 Markdown files and 46 supporting files, including scripts, fixtures and images. Some plans describe ongoing work. Check current behavior against the code and tests before following an older plan.

## Documentation hygiene rules

Every file under `docs/` and root Markdown files are checked in CI by `.github/workflows/doc-hygiene.yml`:

- Run `node scripts/verify-doc-hygiene.js` to check for EUI-64s, RFC 6598 CGNAT addresses and `tail*.ts.net` hostnames. The script checks private deployment names only when maintainers supply `OSI_DOC_HYGIENE_TERMS`. Run `node scripts/verify-doc-hygiene.js --require-terms` to fail if the list is missing. Use example values from `AGENTS.md` (`0016C001F1000001`, `A840410000000001`, `100.x.y.z`, `<tailnet>.ts.net`).
- Run `node .claude/skills/anti-slop-writing/slop-check.js <files>` before opening a PR on prose changes.
- Keep `AGENTS.md` under 30,720 bytes (`node scripts/verify-agents-size.js`); place long reference material under `docs/` and link to it.
