"""Acceptance case modules. Every case module exposes ``CASE`` metadata and ``run_case``.

Discovery, duplicate-ID refusal and execution order have one owner: ``run.discover(suite)``
(sorted by ``CASE['order']``). The per-suite catalogue is locked by ``test_case_inventory.py``.
"""
