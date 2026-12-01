# D11 — Dependency and License Assessment

**Project:** ORVEX  
**Workstream:** R6 — Go Userbot Architecture Proposal (Finalizing R0 Seed)  
**Deliverable ID:** D11  
**Master Specification:** [`research.md`](../../research.md)  
**Verified Sources:** `gotd/td` (`0cf3869d`) `go.mod` & `LICENSE` (inspected in R4 [`06-gotd-technical-assessment.md`](06-gotd-technical-assessment.md))  
**Date:** `2026-12-01`  
**Status:** Complete (Pending Review)

> **Governance Note:** No `go.mod` or dependency has been added to ORVEX during research. This document assesses verified `gotd/td` dependencies and candidate ORVEX dependencies for approval prior to Phase 0 implementation.

---

## 1. Go Toolchain Requirement

- **Verified Fact (`gotd/td` `go.mod:3`):** `gotd/td` (`0cf3869d`) specifies `go 1.26.0`.
- **Implication:** ORVEX's `go.mod` will require Go `>= 1.26.0` to build against `gotd/td` at the pinned baseline.

---

## 2. Core MTProto Foundation (`gotd/td`) & Verified Direct Dependencies

| Module | Version (`0cf3869d`) | License | Role & Operational Importance | Audit / Security Notes |
| --- | --- | --- | --- | --- |
| `github.com/gotd/td` | `0cf3869d` | **MIT** | Core MTProto 2.0, `telegram.Client`, `updates`, `peers`, `uploader`, `downloader` | MIT compatible; active Layer 234 support |
| `github.com/gotd/ige` | `v0.3.0` | MIT *(gotd org)* | AES-IGE block cipher for MTProto | Critical crypto path; small focused package |
| `github.com/gotd/tl` | `v0.4.0` | MIT *(gotd org)* | TL schema parser/generator support | Build/schema tooling |
| `github.com/awnumar/memguard` | `v0.23.0` | Apache-2.0 | Protected memory (`srpguard` for 2FA SRP passwords) | Security-critical; uses `memcall` |
| `github.com/cenkalti/backoff/v4` | `v4.3.0` | MIT | Exponential backoff for `Client` reconnects | Low risk |
| `github.com/beevik/ntp` | `v1.5.0` | BSD-2-Clause | Optional NTP server time sync | Optional runtime path |
| `github.com/refraction-networking/utls` | `v1.8.2` | BSD-3-Clause | Optional uTLS transport | Track CVEs if TLS transport used |
| `github.com/coder/websocket` / `nhooyr.io/websocket` | `v1.8.15` / `v1.8.17` | ISC | Optional WebSocket transport | Track CVEs if WS transport used |
| `go.opentelemetry.io/otel` (+ `metric`, `trace`, `sdk/metric`) | `v1.47.0` | Apache-2.0 | Tracing & metrics instrumentation | Optional; noop by default if unconfigured |
| `go.uber.org/zap` | `v1.28.0` | MIT | Structured logging (`logzap`) | Standard Go ecosystem logger |
| `golang.org/x/crypto`, `net`, `sync`, `tools` | `v0.54.0`..`v0.48.0` | BSD-3-Clause | Core crypto, networking, `singleflight`/`errgroup` | Official Go extended stdlib |
| `github.com/pion/webrtc/v4` (+ `ice/v4`, `dtls/v3`, `srtp/v3`, `turn/v5`, `stun/v3`) | `v4.2.18` | MIT | Pulled into `gotd/td` `go.mod` for `telegram/calls` | **Module-graph vs. Binary:** Present in `go.mod`/`go.sum` and vulnerability/license audit surface, but excluded from compiled binary via Go dead-code elimination as long as ORVEX does not import `telegram/calls`. |

*(Note: Direct license inspection in R4 verified `gotd/td` root `LICENSE` = MIT; sub-dependency licenses above are standard OSS licenses subject to automated `go-licenses` / SBOM verification in Phase 0 CI.)*

---

## 3. Candidate ORVEX Dependencies (Pre-Implementation Selection)

| Capability | Candidate Package | License | Rationale & Trade-Offs |
| --- | --- | --- | --- |
| **Embedded Persistence (SQLite)** | `modernc.org/sqlite` *(Pure Go)* vs. `github.com/mattn/go-sqlite3` *(CGo)* | BSD-3-Clause (`modernc`) / MIT (`mattn`) | **Recommend `modernc.org/sqlite`** for MVP: zero CGo cross-compilation friction (`CGO_ENABLED=0` static binaries), WAL mode supported; trade-off is slightly higher binary size vs. CGo. |
| **Session Encryption at Rest** | Go stdlib `crypto/aes` + `crypto/cipher` (AES-256-GCM) + `crypto/sha256` (`KeyID`) + `crypto/rand` (96-bit nonce) | BSD-3-Clause | Zero new third-party crypto dependencies; standard AEAD with versioned envelope (`D13`). |
| **CLI / Config Parsing** | Go stdlib `flag` + `os` env (or `gopkg.in/yaml.v3` already in `gotd` `go.mod`) | BSD-3-Clause / MIT | Reuses `yaml.v3` already in module graph if YAML config is chosen; avoids heavy CLI frameworks. |
| **Testing** | Go stdlib `testing` + `github.com/stretchr/testify` *(already in `gotd` `go.mod`)* | MIT | Zero net-new dependency footprint. |

---

## 4. License & Supply-Chain Policy for ORVEX

1. **Zero Copyleft Runtime Dependencies:** Unlike `Ultroid` (`AGPL-3.0`) and `Userge` (`GPL-3.0`), `gotd/td` is **MIT** and all candidate ORVEX dependencies are **MIT / BSD / Apache-2.0 / ISC**.
2. **Pinning & Verification:** Pin `gotd/td` by commit/tag in `go.mod`, verify `go.sum` checksums, and run `govulncheck` + license checks in Phase 0.
