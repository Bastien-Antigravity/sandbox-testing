#!/usr/bin/env python
# coding:utf-8
# cli:allow-print

"""
ESSENTIAL PROCESS:
Orchestrates multi-service YAML test scenarios across the Bastien-Antigravity fleet in
'native' (local child processes) or 'docker' (Docker Compose) modes.
Boundary failure policy: Fail-Fast + Guaranteed Teardown (raises on missing specs,
implementation files, or compose files; executes without shell=True; tears down all
spawned processes and containers in finally unless --keep-alive is explicitly requested).

DATA FLOW:
1. Input: YAML scenario specification path, execution mode, and workspace root.
2. Logic: Spawns declared services or Docker infrastructure, waits, and runs Go/Python validations.
3. Output: Deterministic exit status (0 on verified completion, 1 on any missing/failing step).

KEY PARAMETERS:
- mode: Execution mode ('native' or 'docker').
- workspace_root: Root directory of the Bastien-Antigravity workspace.
- keep_alive: When True, skips automatic teardown after scenario completion for live inspection.
"""

from argparse import ArgumentParser as argparseArgumentParser
from pathlib import Path as pathlibPath
from shlex import split as shlexSplit
from subprocess import (
    CalledProcessError as subprocessCalledProcessError,
    Popen as subprocessPopen,
    TimeoutExpired as subprocessTimeoutExpired,
    run as subprocessRun,
)
from sys import executable as sysExecutable, exit as sysExit
from time import sleep as timeSleep
from typing import Any as typeAny, List as typeList, Optional as typeOptional
from yaml import safe_load as yamlSafeLoad

# -----------------------------------------------------------------------------------------------


class ScenarioRunner:
    """Manages deterministic execution and guaranteed teardown of multi-service sandbox scenarios."""

    Name = "ScenarioRunner"

    # -----------------------------------------------------------------------------------------------

    def __init__(self, *, mode: str, workspace_root: str) -> None:
        self.mode = mode
        self.workspace_root = pathlibPath(workspace_root).resolve()
        self.sandbox_root = self.workspace_root / "sandbox-testing"
        self.processes: typeList[subprocessPopen[typeAny]] = []
        self.active_containers: bool = False

    # -----------------------------------------------------------------------------------------------

    def log(self, *, msg: str, level: str = "INFO") -> None:
        """Emits structured CLI telemetry for scenario orchestration steps."""
        print(f"[{level}] [{self.Name}] {msg}")

    # -----------------------------------------------------------------------------------------------

    def run_native(self, *, service_name: str, cmd_args: typeAny) -> subprocessPopen[typeAny]:
        """Spawns a native service process strictly with shell=False and tracks it for teardown."""
        if not service_name or not str(service_name).strip():
            raise ValueError("ScenarioRunner : Service name is required for start_service step.")

        curr_dir = (self.workspace_root / str(service_name)).resolve()
        if not curr_dir.is_dir():
            raise FileNotFoundError(f"Service workspace directory not found: {curr_dir}")

        if isinstance(cmd_args, list):
            argv = [str(a) for a in cmd_args if str(a).strip()]
        elif isinstance(cmd_args, str):
            argv = shlexSplit(cmd_args)
        else:
            raise ValueError(f"Unsupported command arguments for service '{service_name}': {cmd_args!r}")

        if not argv:
            raise ValueError(f"Empty command arguments for service '{service_name}'.")

        self.log(msg=f"Spawning native service: {service_name} ({' '.join(argv)})")
        try:
            process = subprocessPopen(argv, cwd=str(curr_dir), shell=False)
            self.processes.append(process)
            return process
        except OSError as exc:
            self.log(msg=f"Failed to start native service '{service_name}': {exc}", level="ERROR")
            raise

    # -----------------------------------------------------------------------------------------------

    def run_docker(self) -> None:
        """Starts sandbox Docker Compose infrastructure, failing fast if compose file is missing."""
        compose_path = self.sandbox_root / "00-Environment" / "config" / "docker-compose.yaml"
        if not compose_path.is_file():
            self.log(msg=f"Docker Compose file not found: {compose_path}", level="ERROR")
            raise FileNotFoundError(f"Docker Compose file not found: {compose_path}")

        self.log(msg=f"Spinning up Docker infrastructure: {compose_path.name}")
        try:
            subprocessRun(["docker", "compose", "-f", str(compose_path), "up", "-d"], check=True)
            self.active_containers = True
        except (subprocessCalledProcessError, OSError) as exc:
            self.log(msg=f"Docker initialization failed: {exc}", level="ERROR")
            raise

    # -----------------------------------------------------------------------------------------------

    def run_implementation(self, *, step_path: str) -> None:
        """Executes Go or Python technical validation logic, failing fast if missing or unsupported."""
        self.log(msg=f"Executing validation logic: {step_path}")

        parts = step_path.split("::")
        rel_path = parts[0].replace("implementations/", "02-Scenarios/")
        file_path = (self.sandbox_root / rel_path).resolve()

        if not file_path.is_file():
            self.log(msg=f"Implementation file not found at {file_path}", level="ERROR")
            raise FileNotFoundError(f"Implementation file not found: {file_path}")

        try:
            if file_path.suffix == ".go":
                cmd = ["go", "test", "-v", "."]
                if len(parts) > 1 and parts[1].strip():
                    cmd.extend(["-run", parts[1].strip()])
                subprocessRun(cmd, cwd=str(file_path.parent), shell=False, check=True)
            elif file_path.suffix == ".py":
                subprocessRun([sysExecutable, str(file_path)], shell=False, check=True)
            else:
                raise ValueError(f"Unsupported scenario implementation file type: {file_path.suffix}")
        except subprocessCalledProcessError as exc:
            self.log(msg=f"Validation failed: {exc}", level="ERROR")
            raise

    # -----------------------------------------------------------------------------------------------

    def stop_all(self) -> None:
        """Terminates all spawned native processes and stops Docker Compose containers cleanly."""
        self.log(msg="Cleaning up scenario resources...")
        for proc in list(self.processes):
            if proc.poll() is not None:
                continue
            try:
                proc.terminate()
                proc.wait(timeout=5)
            except (subprocessTimeoutExpired, OSError) as exc:
                self.log(msg=f"Escalating process termination (PID {proc.pid}): {exc}", level="WARNING")
                try:
                    proc.kill()
                    proc.wait(timeout=5)
                except (subprocessTimeoutExpired, OSError) as kill_exc:
                    self.log(msg=f"Process kill wait failed (PID {proc.pid}): {kill_exc}", level="ERROR")
        self.processes.clear()

        if self.active_containers:
            compose_path = self.sandbox_root / "00-Environment" / "config" / "docker-compose.yaml"
            subprocessRun(["docker", "compose", "-f", str(compose_path), "down"], shell=False, check=False)
            self.active_containers = False

    # -----------------------------------------------------------------------------------------------

    def execute(self, *, scenario_path: str) -> None:
        """Loads and executes a YAML scenario specification end-to-end."""
        scenario_file = pathlibPath(scenario_path)
        if not scenario_file.is_file():
            scenario_file = self.sandbox_root / "01-Specifications" / pathlibPath(scenario_path).name

        if not scenario_file.is_file():
            raise FileNotFoundError(f"Scenario file not found: {scenario_path}")

        with open(scenario_file, "r", encoding="utf-8") as handle:
            scenario = yamlSafeLoad(handle) or {}

        self.log(msg=f"Starting Scenario: {scenario.get('name', 'Unnamed')}")

        if self.mode == "docker":
            self.run_docker()

        raw_steps = scenario.get("steps")
        steps = raw_steps if isinstance(raw_steps, list) else []
        if not steps and isinstance(scenario.get("scenario"), list):
            steps = scenario["scenario"]

        for step in steps:
            if not isinstance(step, dict):
                continue
            action = step.get("action")
            if action == "start_service":
                self.run_native(service_name=str(step.get("service", "")), cmd_args=step.get("args", []))
            elif action == "wait":
                duration = float(step.get("duration", 1))
                self.log(msg=f"Waiting {duration}s...")
                timeSleep(duration)

            impl: typeOptional[str] = step.get("step")
            if impl:
                self.run_implementation(step_path=str(impl))

        self.log(msg="Scenario completed successfully.")


# -----------------------------------------------------------------------------------------------


def main() -> None:
    """CLI entrypoint for Bastien-Antigravity Scenario Orchestrator."""
    parser = argparseArgumentParser(description="Bastien-Antigravity Scenario Orchestrator")
    parser.add_argument("scenario", help="Path or filename of YAML scenario specification")
    parser.add_argument("--mode", choices=["native", "docker"], default="native")
    parser.add_argument("--root", default="..", help="Workspace root")
    parser.add_argument("--keep-alive", action="store_true", help="Keep spawned processes/containers running after completion")
    args = parser.parse_args()

    runner = ScenarioRunner(mode=args.mode, workspace_root=args.root)
    exit_code = 0
    try:
        runner.execute(scenario_path=args.scenario)
    except KeyboardInterrupt:
        runner.log(msg="Interrupted by user.", level="WARNING")
        exit_code = 130
    except Exception as exc:
        runner.log(msg=f"Fatal scenario error: {exc}", level="CRITICAL")
        exit_code = 1
    finally:
        if not args.keep_alive or exit_code != 0:
            runner.stop_all()

    if exit_code != 0:
        sysExit(exit_code)


if __name__ == "__main__":
    main()
