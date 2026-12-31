---
microservice: sandbox-testing
type: session-state
status: active
tags:
  - '#service/sandbox-testing'
  - '#type/session-state'
  - '#state/active'
  - '#zone/3-fleet'
---

# AI Session State: sandbox-testing

Mission-ID: MISSION-AUTONOMOUS-001
Trace-ID: TRACE-AUTONOMOUS-001
Status: Active / Ready

- **2026-12-07 (Phase 4 Data-Plane Security)**: Added `TestPhase5HybridSecurity` in `02-Scenarios/go/phase5_hybrid_security_test.go` covering SafeSocket `auto-hello` spoof/rogue-CA rejection, live `nats-server` `verify_and_map` role subject ACL enforcement, scoped RSA/Machine B `node-bundle` zero-secret leakage, HTTP M2M + OpenMFE SSRF allowlists, Google OIDC PKCE/JWKS + viewer/admin RBAC, and TimescaleDB `verify-full` + least-privilege SQL role contracts.

- **2026-12-07 (Dead-Code Pruning)**: Removed unused helper `contains` in `02-Scenarios/go/test_utils.go` (`staticcheck U1000` clean).

- **2026-12-13 (SafeSocket RC Hardening Scenarios)**: Added `02-Scenarios/go/safe_socket_rc_hardening_test.go` verifying cross-repo `microservice-toolbox/conn_manager` + `wiretap` + `safe-socket` dual-mode `auto-hello` fail-closed TLS policy (`ErrTLSCredentialsRequired`, `ValidateTLSMode`, `PeerVerification`), `udp-reliable` ordered sliding-window delivery & terminal `ErrDeliveryFailed`, and SHM exclusive `StatusConnecting` ownership (`ErrShmBusy`) & monotonic session generation recovery.


- **2026-12-22 (Hollow Test Elimination — Mission: `ECOSYSTEM-STABILIZATION-2026-12-22`)**: Added deterministic `sys.argv` assertion to `02-Scenarios/go/test_job.py` while preserving stdout lines, reducing fleet-wide `HOLLOW_TEST` advisories to `0`.
- **2026-12-30 (RC2 Drop-In Logger Coverage & Cross-Repo Python `.venv` CI — Mission: `TOOLBOX-RC2-HARDENING-2026-12-30`)**: Extended `02-Scenarios/go/microservice_toolbox_logger_dropin_test.go` (`wiretap`, `network.GRPCServer`, `teleremote`), wired `TestMicroserviceToolboxLoggerDropIn` and `08-Squad-Agent` `.venv` + CGO FFI provisioning into `.github/workflows/ci.yml`, and replaced retired `APP_LOGGER_PROFILE` with `LOGGER_PROFILE` in `02-Scenarios/python/scaffolding_scenario_test.py`.
