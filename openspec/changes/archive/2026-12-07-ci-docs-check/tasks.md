# Tasks

## 1. Spec

- [x] 1.1 Author accepts ADR-0024, the proposal and the spec delta in chat; `openspec validate ci-docs-check --strict` passes; spec-only commit

## 2. Workflow

- [x] 2.1 `.github/workflows/docs.yml` (ADR-0024) and a comment in `ci-cd.yml` linking the two path lists; tested locally, including a broken link
- [x] 2.2 A docs-only push runs `docs` green and starts no `ci-cd` run; a PR to `main` — *docs-only pushes on `m5-production`: `23a1d0d` (2026-12-06, docs run 47592385917) and `c80a9b8` (2026-12-06, docs run 47597747026), each with `docs` green and no other workflow run for the commit; PR #1 to `main`: `docs` green on `pull_request` (run 45728443425), merged 2026-11-26*

## 3. Close

- [x] 3.1 After the merge: `openspec archive ci-docs-check` — *2026-12-07, after the M2 archive, whose `delivery-pipeline` spec this change adds to*
