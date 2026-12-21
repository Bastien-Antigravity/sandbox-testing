---
title: Sandbox Testing Hub
type: repository
status: active
microservice: sandbox-testing
tags:
- '#service/sandbox-testing'
- '#type/repository'
- '#state/active'
- '#zone/3-fleet'
---

# 🧪 Sandbox Testing Hub

The central command for validation, resilience testing, and chaos engineering across the Bastien-Antigravity fleet.

## 📐 Project Structure (The 2-Digit Standard)

This repository follows a structured boundary system to ensure predictable navigation and high maintainability:

- **`00-Environment`**: Infrastructure as Code (Docker Compose, NATS configurations, and network topologies).
- **`01-Specifications`**: BDD-style YAML files defining the "What" (Business Scenarios).
- **`02-Scenarios`**: Technical implementations in Go, Rust, or Python defining the "How" (Validation Logic).
- **`03-Orchestration`**: Management scripts and the `scenario_orchestrator.py` that ties everything together.
- **`04-Reporting`**: Centralized output for logs, test results, and performance audit trails.

## 🚀 Quick Start

### 1. Verify Standalone Go Scenarios Build
```bash
make verify-standalone
```

### 2. Run Go Parity Scenarios
```bash
make test
```

### 3. Run Python Scenarios
```bash
make test-python
```

### 4. Execute a YAML Scenario via the Orchestrator
```bash
python3 03-Orchestration/scenario_orchestrator.py 01-Specifications/FEAT-000-hello-world.yaml --mode native
```

## 🛠️ Adding New Tests

1.  **Define the Specification**: Create a new `FEAT-XXX.yaml` in `01-Specifications/`.
2.  **Implement the Logic**: Add the corresponding test code in `02-Scenarios/<language>/`.
3.  **Validate**: Run `make test`, `make test-python`, or `python3 03-Orchestration/scenario_orchestrator.py <spec.yaml>`.

## 🛡️ Reliability Guarantees
- **Atomic Cleanup**: The orchestrator ensures that all spawned processes and containers are terminated on failure or completion.
- **Environment Isolation**: Support for Docker-mode ensures that tests run in a clean, reproducible network environment.
- **Shared Memory Testing**: Specific support for high-throughput testing via shared-memory and safe-socket protocols.
