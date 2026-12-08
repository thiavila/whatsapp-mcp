---
gsd_state_version: "1.0"
status: in_progress
last_updated: "2026-12-08"
last_activity: 2026-12-08
last_activity_desc: Transactional reconciliation rebased onto main; dormant-WAL reader regression fixed and independently re-reviewed.
state_head: HEAD
---

# State

Last activity: 2026-12-08 - Rebased onto origin/main 2698b03; dormant-WAL sidecars are safely adopted under SQLite locking; 148 maintenance tests pass locally.

## Current work

Quick 261201-db: implementation and independent review closure are complete. Publication is queued behind the existing draft PR #28; no production reconciliation was run.

## Blockers/Concerns

Production recovery remains stopped. The controller uses an in-place transactional DDL migration on the pinned live inode, durable intent/commit receipts, exact state classification and final snapshot verification. Dormant WAL readers retain SQLite locking and admit only the reader-created empty WAL/SHM transition. Do not open a second PR while draft PR #28 occupies the serial queue, and do not retry reconciliation before this controller passes the official PR/CI/bootstrap gates.

### Quick Tasks Completed

| # | Description | Date | Commit | Status | Directory |
|---|-------------|------|--------|--------|-----------|
| 261109-ecg | Recuperar Telegram e corrigir recuperação de migrações Hermes; instalação de infraestrutura pendente | 2026-11-09 | d1b39d7 | pending-rollout | [261109-ecg-hermes-migration-recovery](./quick/261109-ecg-hermes-migration-recovery/) |
| 261110-cli | Alinhar atomicamente CLI global e dashboard ao checkout candidato | 2026-11-10 | HEAD | complete | [261110-cli-hermes-atomic-cli-cutover](./quick/261110-cli-hermes-atomic-cli-cutover/) |
| 261130-lid | Nomes de contatos em conversas diretas entregues por LID (bridge + MCP server) | 2026-11-30 | HEAD | pending-rollout | [261130-lid-lid-contact-names](./quick/261130-lid-lid-contact-names/) |
| 261201-db | Restringir inventário de bancos Hermes aos stores gerenciados e vinculados ao recibo | 2026-12-01 | HEAD | complete | [261201-db-managed-database-inventory](./quick/261201-db-managed-database-inventory/) |
| 261207-kd7 | Login Google, auditoria e ciclo de release dos MCPs pessoais no Hetzner | 2026-12-07 | HEAD | pending-review-and-rollout | [261207-kd7-login-google-isolamento-auditoria-e-cicl](./quick/261207-kd7-login-google-isolamento-auditoria-e-cicl/) |
