# ORVEX Research Documentation

**Project:** ORVEX (Go Telegram MTProto Userbot)  
**Stage:** Pre-development / Research (`Development authorization: Not granted`)  
**Master Specification:** [`research.md`](../../research.md)  
**Last Updated:** `2026-12-01`

---

## Governance Notice

All work in this directory is governed by [`research.md`](../../research.md) as the single source of truth.  
No production code, runtime, plugin system, command handler, or prototype is authorized during the research phase. Workstreams are executed sequentially and require explicit review and approval before advancing.

---

## Workstream Status

| Workstream | Title | Status | Primary Document(s) |
|---|---|---|---|
| **R0** | Research Baseline and Repository Inventory | **Approved** | [00-research-baseline.md](00-research-baseline.md) |
| **R1** | Telegram MTProto Fundamentals | **Approved** | [01-mtproto-fundamentals.md](01-mtproto-fundamentals.md) |
| **R2** | Python Client API Research | **Approved** | [02-python-client-api-comparison.md](02-python-client-api-comparison.md) |
| **R3** | Userbot Feature and UX Research | **Approved** | [03-ultroid-feature-ux-study.md](03-ultroid-feature-ux-study.md), [04-userge-feature-architecture-study.md](04-userge-feature-architecture-study.md), [05-feature-inventory.md](05-feature-inventory.md) |
| **R4** | Go MTProto Foundation Research | **Approved** | [06-gotd-technical-assessment.md](06-gotd-technical-assessment.md) |
| **R5** | Cross-Reference Architecture Analysis | **Complete (Pending Review)** | [07-cross-reference-analysis.md](07-cross-reference-analysis.md) |
| **R6** | Go Userbot Architecture Proposal | Not Started | `07-architecture-proposal.md` .. `13-development-roadmap.md` *(planned)* |

---

## R0 Deliverable Mapping

| R0 Deliverable (from `research.md` Section 5) | Location | Status |
|---|---|---|
| **Research Baseline** | [00-research-baseline.md](00-research-baseline.md) (Sections 3, 4.1) | Documented & Verified |
| **Reference Inventory** | [00-research-baseline.md](00-research-baseline.md) (Sections 4.2, 5) | Documented & Verified |
| **Source Reliability Assessment** | [00-research-baseline.md](00-research-baseline.md) (Sections 4.3, 6, 10) | Documented & Verified |
| **License and Dependency Report** | [00-research-baseline.md](00-research-baseline.md) (Sections 4.4, 8) | Documented & Verified |

---

## Expected Final Deliverables Tracker (D01–D15)

| ID | Deliverable | Workstream | Status | Document |
|---|---|---|---|---|
| D01 | Research Baseline | R0 | **Approved** | [00-research-baseline.md](00-research-baseline.md) |
| D02 | MTProto Fundamentals | R1 | **Approved** | [01-mtproto-fundamentals.md](01-mtproto-fundamentals.md) |
| D03 | Pyrogram/Kurigram Comparison | R2 | **Approved** | [02-python-client-api-comparison.md](02-python-client-api-comparison.md) |
| D04 | Ultroid Feature Study | R3 | **Approved** | [03-ultroid-feature-ux-study.md](03-ultroid-feature-ux-study.md) |
| D05 | Userge Feature Study | R3 | **Approved** | [04-userge-feature-architecture-study.md](04-userge-feature-architecture-study.md) |
| D06 | gotd Technical Assessment | R4 | **Approved** | [06-gotd-technical-assessment.md](06-gotd-technical-assessment.md) |
| D07 | Feature Inventory | R3 | **Approved** | [05-feature-inventory.md](05-feature-inventory.md) |
| D08 | Cross-Reference Analysis | R5 | **Complete (Pending Review)** | [07-cross-reference-analysis.md](07-cross-reference-analysis.md) |
| D09 | Architecture Proposal | R6 | Not Started | — |
| D10 | Component Responsibility Matrix | R6 | Not Started | — |
| D11 | Dependency and License Assessment | R0 (seed) / R6 (final) | Seeded in R0 | [00-research-baseline.md](00-research-baseline.md) |
| D12 | Resource and Performance Strategy | R6 | Not Started | — |
| D13 | Security and Reliability Strategy | R6 | Not Started | — |
| D14 | Architecture Decision Records | R6 | Not Started | — |
| D15 | Development Roadmap | R6 | Not Started | — |
