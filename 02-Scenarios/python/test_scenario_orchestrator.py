#!/usr/bin/env python
# coding:utf-8

"""
ESSENTIAL PROCESS:
Unit and adversarial tests for the hardened sandbox-testing ScenarioRunner orchestrator.

DATA FLOW:
1. Constructs isolated temporary workspace fixtures containing synthetic services and YAML specs.
2. Exercises missing compose files, missing implementation files, unsupported suffixes, shell=False
   command execution, and deterministic child-process teardown via stop_all().
3. Verifies zero false-green completions and zero leaked background processes.

KEY PARAMETERS:
- tmp_path: Pytest isolated temporary directory fixture.
"""

from importlib.util import module_from_spec as importlibModuleFromSpec, spec_from_file_location as importlibSpecFromFileLocation
from pathlib import Path as pathlibPath
from sys import executable as sysExecutable
from pytest import raises as pytestRaises

ORCH_PATH = pathlibPath(__file__).resolve().parents[2] / "03-Orchestration" / "scenario_orchestrator.py"
_SPEC = importlibSpecFromFileLocation("scenario_orchestrator", str(ORCH_PATH))
assert _SPEC is not None and _SPEC.loader is not None
_MOD = importlibModuleFromSpec(_SPEC)
_SPEC.loader.exec_module(_MOD)
ScenarioRunner = _MOD.ScenarioRunner

# -----------------------------------------------------------------------------------------------


def test_scenario_runner_fails_fast_on_missing_implementation_and_compose(tmp_path: pathlibPath) -> None:
    """Missing implementation files or Docker Compose configs raise FileNotFoundError instead of false-green."""
    sandbox_root = tmp_path / "sandbox-testing"
    (sandbox_root / "01-Specifications").mkdir(parents=True)
    runner = ScenarioRunner(mode="docker", workspace_root=str(tmp_path))

    with pytestRaises(FileNotFoundError):
        runner.run_docker()

    with pytestRaises(FileNotFoundError):
        runner.run_implementation(step_path="02-Scenarios/go/does_not_exist.go::TestMissing")

    bad_ext = sandbox_root / "02-Scenarios" / "notes.txt"
    bad_ext.parent.mkdir(parents=True, exist_ok=True)
    bad_ext.write_text("not executable\n", encoding="utf-8")
    with pytestRaises(ValueError):
        runner.run_implementation(step_path="02-Scenarios/notes.txt")


# -----------------------------------------------------------------------------------------------


def test_scenario_runner_executes_without_shell_and_stops_processes(tmp_path: pathlibPath) -> None:
    """run_native runs without shell interpolation and stop_all terminates all spawned child processes."""
    svc_dir = tmp_path / "demo-service"
    svc_dir.mkdir(parents=True)
    marker = tmp_path / "should_not_exist.txt"

    runner = ScenarioRunner(mode="native", workspace_root=str(tmp_path))
    try:
        proc = runner.run_native(
            service_name="demo-service",
            cmd_args=[sysExecutable, "-c", "import time; time.sleep(30)", f"; touch {marker}"],
        )
        assert proc.poll() is None
        assert not marker.exists()
    finally:
        runner.stop_all()

    assert proc.poll() is not None
    assert runner.processes == []
    assert not marker.exists()
