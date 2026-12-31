#!/usr/bin/env python
# coding:utf-8

"""
ESSENTIAL PROCESS:
SCENARIO TEST: End-to-End Multi-Protocol Integration Suite for 08-Squad-Agent
Location: sandbox-testing/02-Scenarios/python/squad_agent_e2e_test.py
Exercises FastAPI REST endpoints, live TCP gRPC SquadControlService, AutoRepair
incident workflows, and NATS JetStream SQUAD_FLEET_STATE state-mutation persistence
against an isolated temporary vault (zero mutation of live workspace or live DBs).

DATA FLOW:
1. Provisions an isolated temporary vault with MODE-MANUAL.md and AI-Session-State.md
   and wires CommandController, AutoRepairCoordinator, DualSquadEventBus (JetStream),
   FastAPI SquadRESTHandler, and live ephemeral gRPC SquadControlService.
2. Executes REST E2E flows: /api/v1/status, /api/v1/contracts, /api/v1/squad/commands,
   /api/v1/squad/brains, chat post/get, AutoRepair toggle/reject/unfreeze, and 403 guard.
3. Connects a real grpc.aio.insecure_channel + SquadControlServiceStub to the live gRPC
   server, verifying GetStatus, GetActiveMode, SwitchMode, and invalid-mode rejection.
4. Verifies durable JetStream SQUAD_FLEET_STATE envelopes across every state mutation.

KEY PARAMETERS:
- tmp_path: Pytest isolated temporary directory for vault files.
"""

from asyncio import gather as asyncioGather, run as asyncioRun
from json import loads as jsonLoads
from os import environ as osEnviron
from pathlib import Path as pathPath
from socket import AF_INET as socketAFInet, SOCK_STREAM as socketSockStream, socket as socketSocket
from sys import path as sysPath
from types import SimpleNamespace as typesSimpleNamespace
from typing import Any as typeAny, Dict as typeDict, List as typeList, Tuple as typeTuple
from unittest.mock import AsyncMock as mockAsyncMock, MagicMock as mockMagicMock, patch as mockPatch

from fastapi import FastAPI as fastapiFastAPI
from fastapi.testclient import TestClient as fastapiTestClient
from grpc import aio as grpcAio
from nats.js.errors import NotFoundError as natsJsNotFoundError

# Resolve paths to ecosystem dependencies
TEST_DIR = pathPath(__file__).resolve().parent
WORKSPACE_ROOT = TEST_DIR.parent.parent.parent
SQUAD_AGENT_DIR = WORKSPACE_ROOT / "obsidian-brain" / "08-Squad-Agent"
TOOLBOX_DIR = WORKSPACE_ROOT / "microservice-toolbox" / "python"

for _dep_path in (TOOLBOX_DIR, SQUAD_AGENT_DIR, SQUAD_AGENT_DIR / "src"):
    _dep_str = str(_dep_path)
    if _dep_str in sysPath:
        sysPath.remove(_dep_str)
    sysPath.insert(0, _dep_str)

from microservice_toolbox.logger import ensure_safe_logger as toolboxEnsureSafeLogger
from microservice_toolbox.messaging.config import NatsConfig as toolboxNatsConfig
from microservice_toolbox.version import get_version as toolboxGetVersion
from src.agents.autorepair import AutoRepairCoordinator
from src.core.controller import CommandController
from src.grpc_control import squad_control_pb2, squad_control_pb2_grpc
from src.grpc_control.service import start_grpc_server
from src.messaging.dual_bus import DualSquadEventBus
from src.rest.rest_handler import SquadRESTHandler

# -----------------------------------------------------------------------------------------------


class _InProcessJetStreamBroker:
    """In-process JetStream broker harness storing durable SQUAD_FLEET_STATE messages."""

    def __init__(self) -> None:
        self.streams: typeDict[str, typeAny] = {}
        self.records: typeList[typeTuple[str, typeDict[str, typeAny]]] = []

    async def stream_info(self, name: str) -> typeAny:
        if name not in self.streams:
            raise natsJsNotFoundError(code=404, err_code=10059, description="stream not found")
        return self.streams[name]

    async def add_stream(self, config: typeAny) -> typeAny:
        self.streams[config.name] = typesSimpleNamespace(config=config)
        return self.streams[config.name]

    async def publish(
        self,
        subject: str,
        payload: bytes = b"",
        timeout: typeAny = None,
        stream: typeAny = None,
        headers: typeAny = None,
        msg_ttl: typeAny = None,
    ) -> typeAny:
        decoded = jsonLoads(payload.decode("utf-8"))
        self.records.append((subject, decoded))
        return typesSimpleNamespace(stream="SQUAD_FLEET_STATE", seq=len(self.records), duplicate=False)


# -----------------------------------------------------------------------------------------------


def _pick_ephemeral_port() -> int:
    """Allocates an unused local TCP port for the live gRPC E2E server."""
    with socketSocket(socketAFInet, socketSockStream) as sock:
        sock.bind(("localhost", 0))
        return int(sock.getsockname()[1])


# -----------------------------------------------------------------------------------------------


def _build_isolated_e2e_harness(
    *,
    tmp_path: pathPath,
) -> typeTuple[CommandController, _InProcessJetStreamBroker, pathPath, str]:
    """Builds an isolated vault + CommandController + AutoRepairCoordinator + JetStream bus."""
    vault = tmp_path / "e2e-vault"
    cfg_dir = vault / "00-AI-Orchestration" / "Config"
    cfg_dir.mkdir(parents=True, exist_ok=True)
    (vault / "08-Squad-Agent").mkdir(parents=True, exist_ok=True)

    (cfg_dir / "MODE-MANUAL.md").write_text("---\nactive_mode: 4\n---\n# E2E Mode\n", encoding="utf-8")
    (vault / "00-AI-Orchestration" / "AI-Session-State.md").write_text(
        '---\nactive-protocol: "[[MODE-MANUAL#Mode-4]]"\n---\n',
        encoding="utf-8",
    )
    (vault / "AI-Session-State.md").write_text(
        '---\nactive-protocol: "[[MODE-MANUAL#Mode-4]]"\n---\n',
        encoding="utf-8",
    )

    real_version = toolboxGetVersion(caller_file=str(SQUAD_AGENT_DIR / "main.py"))
    safe_log = toolboxEnsureSafeLogger(mockMagicMock())

    mock_cfg = mockMagicMock()
    mock_cfg.data = {
        "capabilities": {
            "squad_agent": {
                "target_brain_id": "obsidian-brain",
                "autorepair": {"enabled": True},
                "github": {"token": "e2e-synthetic-token", "user": "Bastien-Antigravity"},
            },
            "nats": {"ip": "localhost", "port": "4222", "subject_prefix": "bastien-antigravity"},
            "timescale_db": {"ip": "localhost", "port": "5432"},
        }
    }
    mock_cfg.get_version.return_value = real_version
    mock_cfg.get_listen_addr.return_value = "localhost:8085"
    mock_cfg.get_rest_addr.return_value = "localhost:8085"
    mock_cfg.get_grpc_listen_addr.return_value = "localhost:8087"
    mock_cfg.decrypt_secret.side_effect = lambda val: val

    broker = _InProcessJetStreamBroker()
    bus_cfg = toolboxNatsConfig(servers=["nats://localhost:4222"], client_id="squad_e2e_test")
    bus = DualSquadEventBus(bus_cfg, safe_log, allow_local_fallback=False)
    fake_nc = mockMagicMock()
    fake_nc.jetstream.return_value = broker
    fake_nc.publish = mockAsyncMock()
    fake_nc.close = mockAsyncMock()
    bus.nc = fake_nc
    bus.nats_connected = True

    with mockPatch("src.core.controller.get_pg_pool", return_value=None):
        controller = CommandController(config=mock_cfg, logger=safe_log)
    controller.repo_root = vault / "08-Squad-Agent"
    controller.event_bus = bus

    coordinator = AutoRepairCoordinator(
        config=mock_cfg,
        logger=safe_log,
        pg_pool=None,
        event_bus=bus,
        notif_client=mockAsyncMock(),
    )
    coordinator._incidents["inc-e2e-01"] = {
        "incident_id": "inc-e2e-01",
        "brain_id": "obsidian-brain",
        "service_name": "log-server",
        "tier": 3,
        "status": "AWAITING_APPROVAL",
        "root_cause": "Synthetic E2E test incident",
        "proposed_patch": "",
    }
    for _ in range(4):
        coordinator.circuit_breaker.record_strike("obsidian-brain", "log-server")
    controller.incident_healer = coordinator

    return controller, broker, vault, real_version


# -----------------------------------------------------------------------------------------------


def test_squad_agent_rest_and_autorepair_jetstream_e2e(tmp_path: pathPath) -> None:
    """E2E REST API test verifying status, contracts, chat, AutoRepair mutations, and 403 security."""
    controller, broker, _, expected_version = _build_isolated_e2e_harness(tmp_path=tmp_path)
    app = fastapiFastAPI()
    handler = SquadRESTHandler(controller, controller.logger)
    handler.register_routes(app)

    prev_token = osEnviron.get("GITHUB_TOKEN")
    osEnviron["GITHUB_TOKEN"] = "e2e-synthetic-token"
    try:
        with fastapiTestClient(app) as client:
            # 1. Health & dynamic VERSION.txt status
            resp_status = client.get("/api/v1/status")
            assert resp_status.status_code == 200
            status_body = resp_status.json()
            assert status_body["healthy"] is True
            assert status_body["version"] == expected_version
            assert status_body["brain_id"] == "obsidian-brain"

            # 2. Authoritative Exchange Contracts including JetStream state mutation stream
            resp_contracts = client.get("/api/v1/contracts")
            assert resp_contracts.status_code == 200
            contracts_by_id = {c["id"]: c for c in resp_contracts.json()["contracts"]}
            assert {"rest-sse", "grpc", "nats-event-bus", "postgres-memory"}.issubset(contracts_by_id.keys())
            nats_op_names = {op["name"] for op in contracts_by_id["nats-event-bus"]["operations"]}
            assert "FleetStateMutation" in nats_op_names

            # 3. Commands allowlist & Brain discovery
            resp_cmds = client.get("/api/v1/squad/commands")
            assert resp_cmds.status_code == 200
            cmd_allow_map = {c["name"]: c["allowed_over_rest"] for c in resp_cmds.json()["commands"]}
            assert cmd_allow_map.get("validate-compliance") is True
            assert cmd_allow_map.get("fleet-commander") is False

            resp_brains = client.get("/api/v1/squad/brains")
            assert resp_brains.status_code == 200
            assert any(b["is_primary"] for b in resp_brains.json()["brains"])

            # 4. Adversarial: disallowed mutating subcommand rejected over REST with 403
            resp_forbidden = client.get("/api/v1/squad/run/fleet-commander")
            assert resp_forbidden.status_code == 403

            # 5. Chat message publish + history retrieval
            resp_post_chat = client.post(
                "/api/v1/squad/chat/e2e-session-1",
                json={"message": "@orchestrator verify e2e bus routing"},
            )
            assert resp_post_chat.status_code == 200
            resp_get_chat = client.get("/api/v1/squad/chat/e2e-session-1")
            assert resp_get_chat.status_code == 200
            assert any("verify e2e bus routing" in turn["content"] for turn in resp_get_chat.json()["history"])

            # 6. AutoRepair toggle, incident reject, and circuit-breaker unfreeze -> JetStream events
            resp_toggle = client.post(
                "/api/v1/squad/autorepair/toggle",
                json={"enabled": False, "reason": "e2e-maintenance"},
            )
            assert resp_toggle.status_code == 200
            assert resp_toggle.json()["enabled"] is False

            resp_reject = client.post(
                "/api/v1/squad/incidents/inc-e2e-01/reject",
                json={"reason": "e2e-false-positive"},
            )
            assert resp_reject.status_code == 200
            assert resp_reject.json()["success"] is True

            resp_unfreeze = client.post(
                "/api/v1/squad/autorepair/unfreeze",
                json={"service_name": "log-server"},
            )
            assert resp_unfreeze.status_code == 200
            assert resp_unfreeze.json()["was_frozen"] is True
    finally:
        if prev_token is None:
            osEnviron.pop("GITHUB_TOKEN", None)
        else:
            osEnviron["GITHUB_TOKEN"] = prev_token

    subjects = [subj for subj, _ in broker.records]
    assert "SQUAD_FLEET_STATE" in broker.streams
    assert "bastien-antigravity.squad.state.autorepair_toggled" in subjects
    assert "bastien-antigravity.squad.state.incident_mutated" in subjects
    assert "bastien-antigravity.squad.state.autorepair_service_unfrozen" in subjects


# -----------------------------------------------------------------------------------------------


def test_squad_agent_live_grpc_control_and_jetstream_mode_switch_e2e(tmp_path: pathPath) -> None:
    """Live TCP gRPC SquadControlService E2E test verifying RPC status, mode switch, and fault guards."""
    controller, broker, vault, expected_version = _build_isolated_e2e_harness(tmp_path=tmp_path)
    port = _pick_ephemeral_port()

    async def _run_grpc_flow() -> None:
        server = await start_grpc_server(controller, "localhost", port, controller.logger)
        assert server is not None
        channel = grpcAio.insecure_channel(f"localhost:{port}")
        try:
            stub = squad_control_pb2_grpc.SquadControlServiceStub(channel)

            # 1. GetStatus RPC
            status_resp = await stub.GetStatus(squad_control_pb2.GetStatusRequest())
            assert status_resp.healthy is True
            assert status_resp.version == expected_version

            # 2. GetActiveMode RPC (isolated vault starts in Mode 4)
            mode_before = await stub.GetActiveMode(squad_control_pb2.GetActiveModeRequest())
            assert mode_before.mode == "4"

            # 3. SwitchMode RPC -> atomically updates isolated vault + publishes JetStream event
            switch_resp = await stub.SwitchMode(squad_control_pb2.SwitchModeRequest(mode="1"))
            assert switch_resp.success is True
            mode_after = await stub.GetActiveMode(squad_control_pb2.GetActiveModeRequest())
            assert mode_after.mode == "1"
            assert "active_mode: 1" in (vault / "00-AI-Orchestration" / "Config" / "MODE-MANUAL.md").read_text(
                encoding="utf-8"
            )

            # 4. Adversarial RPC: invalid mode rejected with zero new JetStream event
            records_before_invalid = len(broker.records)
            bad_resp = await stub.SwitchMode(squad_control_pb2.SwitchModeRequest(mode="99"))
            assert bad_resp.success is False
            assert len(broker.records) == records_before_invalid

            if controller._background_tasks:
                await asyncioGather(*list(controller._background_tasks))
        finally:
            await channel.close()
            await server.stop(0)

    asyncioRun(_run_grpc_flow())

    assert len(broker.records) == 1
    subject, envelope = broker.records[0]
    assert subject == "bastien-antigravity.squad.state.mode_switched"
    assert envelope["mutation_type"] == "mode_switched"
    assert envelope["data"]["mode"] == "1"
    assert envelope["timestamp"].endswith("+00:00") or envelope["timestamp"].endswith("Z")
