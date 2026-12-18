# Plans and specs

> **Historical archive:** `docs/superpowers/` holds historical implementation plans, design specs, UI previews, reviews, and execution reports preserved for provenance (235 files, 189 Markdown at `6d694eff`, across `plans/`, `specs/`, `previews/`, `reviews/`, and `reports/`). Documents here record point-in-time intent and can diverge from shipped code. For current documentation, start at [docs/README.md](../README.md) or the active hubs for [architecture](../architecture/README.md), [operations](../operations/README.md), [contracts](../contracts/README.md), and [devices](../devices/README.md), plus [AGENTS.md](../../AGENTS.md) for binding engineering rules.

## Retention rules

This folder keeps the plans and specs that code, migrations, skills, or other documents refer to by path, along with records of work still in progress. Finished records with no remaining repository references live in the maintainers' archive.

A file stays here while one of these conditions holds:

- a file outside this folder refers to it by path or file name (`git grep -lF <file name> -- . ':!docs/superpowers'`);
- its work has an open branch or pull request;
- it is the only description of behavior that ships;
- it is a design preview that a document or test refers to;
- its work is dated 2026-09-20 or later and is still rolling out.

## Hygiene

New plans and specs follow the deployment-identity rule in [AGENTS.md](../../AGENTS.md): no customer names, no farm names, no individual gateway identifiers, and no real EUIs or addresses.
