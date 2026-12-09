#!/usr/bin/env python3
# coding:utf-8

"""
ESSENTIAL PROCESS:
Zone-2 live-fleet RAG retrieval quality and latency ablation benchmark scenario.
Evaluates Recall@5, Recall@10, MRR, nDCG@10, Negative Rejection Rate, and p50/p95 query
latency across five retrieval configurations (vector_only, lexical_only, hybrid_rrf,
hybrid_rerank_boost, hybrid_contextual_graph) against live PostgreSQL + pgvector + BGE-M3.
Boundary failure policy: Cleanly skips with exit code 0 when PostgreSQL or BGE-M3 is offline.

DATA FLOW:
1. Loads curated English/code golden queries from 09-RAG-Engine/tests/fixtures/golden_eval_queries.json.
2. Probes live PostgreSQL/pgvector via RAGFacade; skips cleanly if offline in standalone CI.
3. Runs 5 retrieval ablation configurations via RetrievalEvaluator and prints comparison metrics.

KEY PARAMETERS:
- GOLDEN_DATASET_PATH: Path to golden_eval_queries.json fixture.
- TOP_K: Maximum candidates evaluated per query (default: 10).
"""

from asyncio import run as asyncioRun
from json import dumps as jsonDumps, loads as jsonLoads
from logging import basicConfig as logBasicConfig, getLogger as logGetLogger, INFO as logINFO
from pathlib import Path as pathPath
from sys import path as sysPath
from typing import Any as typeAny, Dict as typeDict, List as typeList, Tuple as typeTuple

# -----------------------------------------------------------------------------------------------

_TEST_DIR = pathPath(__file__).resolve().parent
_WORKSPACE_ROOT = _TEST_DIR.parent.parent.parent
_RAG_ENGINE_DIR = _WORKSPACE_ROOT / "obsidian-brain" / "09-RAG-Engine"
_GOLDEN_DATASET_PATH = _RAG_ENGINE_DIR / "tests" / "fixtures" / "golden_eval_queries.json"

if str(_RAG_ENGINE_DIR) not in sysPath:
    sysPath.insert(0, str(_RAG_ENGINE_DIR))

# -----------------------------------------------------------------------------------------------

async def run_live_rag_ablation() -> typeList[typeDict[str, typeAny]]:
    """Executes the 5-configuration live retrieval ablation benchmark against PostgreSQL."""
    bench_logger = logGetLogger("RAGRetrievalBenchmark")
    from src.core.evaluation import RetrievalEvaluator
    from src.models.request import MQueryRequest

    dataset = jsonLoads(_GOLDEN_DATASET_PATH.read_text(encoding="utf-8"))
    queries = dataset.get("queries", [])

    try:
        from src.core.facade_factory import get_rag_facade
        from src.services.query_engine.hybrid import HybridQueryEngine

        facade = get_rag_facade()
        await facade.vector_store.ping()
    except Exception as exc:
        bench_logger.info(f"[SKIP] Live PostgreSQL / RAGFacade unavailable ({exc}); skipping Zone-2 ablation benchmark.")
        return []

    evaluator = RetrievalEvaluator(abstention_threshold=0.25)
    hybrid_only = HybridQueryEngine(
        config=facade.config,
        logger=facade.logger,
        vector_store=facade.vector_store,
        lexical_store=facade.query_engine.lexical_store,
    )

    async def _vector_only(q: str, k: int) -> typeList[typeTuple[str, float]]:
        res = await facade.vector_store.query([q], n_results=k)
        out: typeList[typeTuple[str, float]] = []
        ids_list = (res.get("ids") or [[]])[0]
        metas = (res.get("metadatas") or [[]])[0]
        dists = (res.get("distances") or [[]])[0]
        for idx in range(len(ids_list)):
            src = metas[idx].get("source_path", "") if isinstance(metas[idx], dict) else ""
            sim = max(0.0, 1.0 - float(dists[idx])) if idx < len(dists) else 0.0
            out.append((src, sim))
        return out

    async def _lexical_only(q: str, k: int) -> typeList[typeTuple[str, float]]:
        res = await facade.query_engine.lexical_store.query(q, n_results=k)
        return [
            (str((item.get("metadata") or {}).get("source_path", "")), float(item.get("score", 0.0)))
            for item in res
        ]

    async def _hybrid_rrf(q: str, k: int) -> typeList[typeTuple[str, float]]:
        res = await hybrid_only.query(MQueryRequest(query_text=q, n_results=k, re_rank=False))
        return [(c.metadata.source_path, float(c.score or 0.0)) for c in res.results]

    async def _hybrid_rerank_boost(q: str, k: int) -> typeList[typeTuple[str, float]]:
        res = await hybrid_only.query(MQueryRequest(query_text=q, n_results=k, re_rank=True))
        return [(c.metadata.source_path, float(c.score or 0.0)) for c in res.results]

    async def _hybrid_contextual_graph(q: str, k: int) -> typeList[typeTuple[str, float]]:
        res = await facade.query(query_text=q, n_results=k, re_rank=True)
        return [(c.metadata.source_path, float(c.score or 0.0)) for c in res.results]

    configs = [
        ("vector_only", _vector_only),
        ("lexical_only", _lexical_only),
        ("hybrid_rrf", _hybrid_rrf),
        ("hybrid_rerank_boost", _hybrid_rerank_boost),
        ("hybrid_contextual_graph", _hybrid_contextual_graph),
    ]

    reports: typeList[typeDict[str, typeAny]] = []
    for cfg_name, fn in configs:
        report = await evaluator.evaluate_configuration(name=cfg_name, queries=queries, query_fn=fn, top_k=10)
        reports.append(report)

    bench_logger.info(jsonDumps(reports, indent=2))
    return reports

# -----------------------------------------------------------------------------------------------

if __name__ == "__main__":
    logBasicConfig(level=logINFO, format="%(message)s")
    asyncioRun(run_live_rag_ablation())
