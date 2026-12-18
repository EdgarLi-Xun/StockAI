"""桌面启动优化的回归：缓存命中、懒加载、批量写入和可中断的错峰。"""
from contextlib import contextmanager
import json
import os
from pathlib import Path
import subprocess
import sys
import threading
import time

import pytest

from backend.cloud.research_control import Control
from backend.cloud.store import json_text
from backend.upgrades.state import State
from test_cloud import cloud


def test_startup_profile_stays_off_unless_requested(tmp_path, monkeypatch):
    from desktop.host import startup_profile
    startup_profile(tmp_path, "prepare", time.perf_counter())
    assert not (tmp_path / "desktop.log").exists()
    monkeypatch.setenv("STOCKAI_STARTUP_PROFILE", "1")
    startup_profile(tmp_path, "prepare", time.perf_counter())
    assert "startup_profile prepare " in (tmp_path / "desktop.log").read_text(encoding="utf-8")


def test_state_put_persists_inplace_edits_from_previous_reads(tmp_path):
    folder = tmp_path / "state"
    key = b"k" * 32
    state = State(folder, key)
    history = state.get("history", [])
    history.append({"id": "1"})
    state.put("history", history)
    assert State(folder, key).get("history") == [{"id": "1"}]
    loaded = State(folder, key).get("history")
    loaded.append({"id": "2"})
    loaded[0]["id"] = "1b"
    state.put("history", loaded)
    assert State(folder, key).get("history") == [{"id": "1b"}, {"id": "2"}]
    profile = state.get("profile", {"name": "old"})
    profile["name"] = "new"
    state.put("profile", profile)
    assert State(folder, key).get("profile") == {"name": "new"}


def test_erasure_verify_cache_is_bound_to_site_and_keys(cloud, tmp_path):
    from backend.cloud.crypto import Keyring
    from backend.cloud.lifecycle import ErasureJournal
    store, keys, _auth, journal, _admin, uid = cloud
    journal.append(uid)
    rows = journal.verify()
    rows[0]["user_id"] = "tampered"
    assert journal.verify()[0]["user_id"] == uid
    original = store.site_id
    store.execute("UPDATE cloud_meta SET value=? WHERE key='site_id'", ("ab" * 16,))
    try:
        with pytest.raises(RuntimeError, match="站点或签名"):
            ErasureJournal(store, keys).verify()
    finally:
        store.execute("UPDATE cloud_meta SET value=? WHERE key='site_id'", (original,))
    other = Keyring.create(tmp_path / "other-keys.json")
    with pytest.raises(RuntimeError, match="站点或签名"):
        ErasureJournal(store, other).verify()


def test_trading_status_queue_respects_pause_and_swallows_errors(monkeypatch):
    import backend.cloud.runtime as runtime_module
    from backend.cloud.runtime import Runtime
    runtime = Runtime.__new__(Runtime)
    runtime.paused = lambda: True
    called = []
    monkeypatch.setattr(runtime_module.collector, "queue_trading_status", lambda store: called.append(store))
    runtime._queue_trading_status()
    assert called == []
    runtime.paused = lambda: False
    runtime.store = object()
    def boom(store):
        raise RuntimeError("busy")
    monkeypatch.setattr(runtime_module.collector, "queue_trading_status", boom)
    runtime._queue_trading_status()


def test_runtime_profile_is_written_only_for_desktop_mode(tmp_path, monkeypatch):
    from backend.cloud.runtime import _startup_profile
    monkeypatch.setenv("STOCKAI_STARTUP_PROFILE", "1")
    log = tmp_path / "desktop.log"
    _startup_profile(log, "runtime_start", time.perf_counter(), desktop=False)
    assert not log.exists()
    _startup_profile(log, "runtime_start", time.perf_counter(), desktop=True)
    assert "startup_profile runtime_start " in log.read_text(encoding="utf-8")


def test_quit_during_host_wait_skips_the_event_loop():
    source = Path("desktop/application.py").read_text(encoding="utf-8")
    assert "if not quitting['value']:app.exec()" in source
    assert source.count("app.exec()") == 1


def test_forward_without_history_does_not_build_upgrade_state(tmp_path, monkeypatch):
    secrets = tmp_path / "secrets"
    secrets.mkdir()
    (secrets / "keys.json").write_text("present", encoding="utf-8")
    def refused(*args, **kwargs):
        raise AssertionError("没有升级历史时不应创建 Manager")
    monkeypatch.setattr("backend.upgrades.manager.Manager.__init__", refused)
    from desktop.upgrade import forward
    assert forward(tmp_path, ["--local"]) is False


def test_state_reload_reuses_verified_bytes_until_the_file_changes(tmp_path, monkeypatch):
    state = State(tmp_path / "state", b"k" * 32)
    state.put("slot", {"n": 1})
    opened = []
    real_open = Path.open
    def open_proxy(self, *args, **kwargs):
        if self.name == "history.jsonl":
            opened.append(args[0] if args else kwargs.get("mode", "r"))
        return real_open(self, *args, **kwargs)
    monkeypatch.setattr(Path, "open", open_proxy)
    assert state.get("slot") == {"n": 1}
    assert state.get("missing", None) is None
    assert opened == []
    monkeypatch.undo()
    line = json.loads(state.path.read_bytes().splitlines()[-1])
    line["signature"] = ("0" if line["signature"][0] != "0" else "1") + line["signature"][1:]
    state.path.write_bytes((json.dumps(line, ensure_ascii=False, separators=(",", ":")) + "\n").encode())
    with pytest.raises(RuntimeError, match="升级状态链损坏"):
        state.get("slot")
    replacement = State(tmp_path / "other", b"k" * 32)
    replacement.put("slot", 1)
    assert State.reuse(replacement.folder, replacement.key) is replacement
    replacement.path.write_bytes(replacement.path.read_bytes()[:-1])
    assert State.reuse(replacement.folder, replacement.key) is None


def test_control_reuses_fresh_verify_and_skips_identical_projection(cloud, monkeypatch):
    store, keys, *_rest, uid = cloud
    calls = []
    original = Control.verify
    def counted(self):
        calls.append(1)
        return original(self)
    monkeypatch.setattr(Control, "verify", counted)
    control = Control(store, keys)
    assert len(calls) == 1
    control.reconcile()
    assert len(calls) == 1
    control.reconcile()
    assert len(calls) == 2
    monkeypatch.undo()
    control.reserve(uid, "job:1", "profile", "explain", {"daily": None, "monthly": None})
    assert control.verify()["usage"] == 1
    assert control.projection_rebuilt is False
    with control.tx() as connection:
        connection.execute("DELETE FROM usage")
    assert control.verify()["usage"] == 1
    assert control.projection_rebuilt is True
    assert control.rows(uid)[0]["id"] == "job:1"
    with control.tx() as connection:
        signature = connection.execute("SELECT signature FROM ledger LIMIT 1").fetchone()["signature"]
        flipped = ("0" if signature[0] != "0" else "1") + signature[1:]
        connection.execute("UPDATE ledger SET signature=?", (flipped,))
    with pytest.raises(RuntimeError, match="不连续或已损坏"):
        control.verify()


def test_public_app_attribute_is_created_on_first_access(tmp_path):
    script = """
import os, sys
sys.path.insert(0, os.environ['REPO'])
import backend.public_app as module
assert 'app' not in module.__dict__
from backend.public_app import create_app
assert 'app' not in module.__dict__
first = module.app
assert module.app is first and 'app' in module.__dict__
print('ok')
"""
    env = os.environ.copy()
    env.update({
        "REPO": str(Path(__file__).resolve().parents[1]),
        "STOCKAI_CLOUD_DATA_DIR": str(tmp_path / "data"),
        "STOCKAI_ERASURE_DIR": str(tmp_path / "erasures"),
        "STOCKAI_MASTER_KEY_FILE": str(tmp_path / "keys.json"),
        "STOCKAI_PUBLIC_URL": "https://stockai.example.com",
        "STOCKAI_CLOUD_NO_BACKGROUND": "1",
        "PYTHONUTF8": "1",
    })
    result = subprocess.run([sys.executable, "-c", script], cwd=env["REPO"], env=env, capture_output=True, text=True, encoding="utf-8")
    assert result.returncode == 0, result.stderr
    assert "ok" in result.stdout


def test_recent_bars_keep_ascending_order_without_scanning_every_row(cloud):
    from backend.cloud.market import _recent_bars
    store = cloud[0]
    older, middle, newest = "2026-01-01T15:00:00+08:00", "2026-01-02T15:00:00+08:00", "2026-01-03T15:00:00+08:00"
    metadata = json_text({"source": "fixture"})
    for ident, stamps in (("SH:000001", (older, middle, newest)), ("SZ:399001", (middle, newest))):
        for stamp in stamps:
            store.execute(
                "INSERT INTO bars(instrument_id,timeframe,ts,open,high,low,close,volume,amount,adjustment,source,source_url,fetched_at,quality,metadata_json) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
                (ident, "1d", stamp, 1, 1, 1, 1, 1, 1, "none", "fixture", "https://example.test/bar", stamp, "valid", metadata),
            )
    found = _recent_bars(store, ["SZ:399001", "SH:000001", "SH:000001"], 2)
    assert [row["ts"] for row in found["SH:000001"]] == [middle, newest]
    assert [row["ts"] for row in found["SZ:399001"]] == [middle, newest]
    assert found["SH:000001"][0]["metadata"] == {"source": "fixture"}
    assert list(found) == ["SH:000001", "SZ:399001"]
    window = store.query(
        "SELECT instrument_id, ts FROM (SELECT instrument_id, ts, ROW_NUMBER() OVER (PARTITION BY instrument_id ORDER BY ts DESC) rn FROM bars WHERE timeframe='1d' AND instrument_id IN ('SH:000001','SZ:399001')) WHERE rn<=2 ORDER BY instrument_id, ts"
    )
    assert [(row["instrument_id"], row["ts"]) for row in window] == [
        ("SH:000001", middle), ("SH:000001", newest), ("SZ:399001", middle), ("SZ:399001", newest),
    ]


def test_sync_spots_writes_stock_and_fund_quotes_in_one_transaction(monkeypatch):
    from backend import collectors, db
    db.execute("UPDATE instruments SET watched=0")
    for ident, symbol, market, name, asset in (
        ("SH:689001", "689001", "SH", "批量甲", "stock"),
        ("SZ:689002", "689002", "SZ", "批量乙", "stock"),
        ("FUND:110022", "110022", "FUND", "批量基金", "fund"),
    ):
        db.execute(
            "INSERT INTO instruments(id,symbol,market,name,asset_class,group_name,watched,rules_json,evidence_json) VALUES(?,?,?,?,?,'',1,'{}','{}')",
            (ident, symbol, market, name, asset),
        )
    monkeypatch.setattr(collectors, "fetch_spots", lambda secids: [
        {"f12": "689001", "f13": 1, "f2": 11.5, "f3": 1, "f18": 11},
        {"f12": "689002", "f13": 0, "f2": 9.5, "f3": -1, "f18": 10},
    ])
    monkeypatch.setattr(collectors, "_fetch_fund", lambda item: {"price": 1.23, "prev_close": 1.2, "change_pct": 2.5, "quote_time": None, "estimated": True})
    batches = []
    real = db.connection
    @contextmanager
    def wrapped():
        bucket = []
        with real() as connection:
            def trace(sql):
                if isinstance(sql, str) and "INSERT INTO market_quotes" in sql:
                    bucket.append(1)
            connection.set_trace_callback(trace)
            yield connection
            connection.set_trace_callback(None)
        if bucket:
            batches.append(len(bucket))
    monkeypatch.setattr(db, "connection", wrapped)
    result = collectors.sync_spots()
    assert result["updated"] == 3 and result["status"] == "success"
    assert batches == [3]
    saved = json.loads(db.one("SELECT payload_json FROM market_quotes WHERE instrument_id='FUND:110022'")["payload_json"])
    assert saved["price"] == 1.23 and saved["kind"] == "spot"


def test_background_delays_wake_when_runtime_closes(cloud, monkeypatch):
    from dataclasses import replace
    from backend.cloud.runtime import START_DELAYS, Runtime
    import backend.cloud.runtime as runtime_module
    store = cloud[0]
    monkeypatch.setattr(runtime_module, "START_DELAYS", {name: 30 for name in START_DELAYS})
    entered = []
    monkeypatch.setattr(Runtime, "_spots", lambda self: entered.append("spots"))
    monkeypatch.setattr(Runtime, "_maintenance", lambda self: entered.append("backup"))
    monkeypatch.setattr(Runtime, "_upgrade_check", lambda self: entered.append("release"))
    monkeypatch.setattr(runtime_module.collector, "queue_trading_status", lambda store: entered.append("trading"))
    runtime = Runtime(replace(store.cfg, background=True))
    runtime.start()
    try:
        started = time.perf_counter()
        runtime.close()
        assert time.perf_counter() - started < 3
    finally:
        if runtime.lock is not None:
            runtime.close()
    assert entered == []


def test_prepare_hands_schema_to_runtime_without_a_second_initialize(tmp_path, monkeypatch):
    from desktop.host import local_config, prepare
    from backend.cloud.runtime import Runtime
    from backend.cloud.store import Store
    prepare(tmp_path)
    calls = []
    original = Store.initialize
    def wrapped(self):
        calls.append(self.path)
        return original(self)
    monkeypatch.setattr(Store, "initialize", wrapped)
    runtime = Runtime(local_config(tmp_path, 8765, False))
    try:
        runtime.start()
        assert calls == []
        assert runtime.store.one("SELECT value FROM cloud_meta WHERE key='desktop_prepared'")["value"] == "1"
    finally:
        runtime.close()


def test_host_close_before_the_server_exists_stops_the_thread(tmp_path, monkeypatch):
    import desktop.host as host_module
    started = threading.Event()
    holder = {}
    def blocking(home):
        started.set()
        while not holder["host"]._stop.is_set():
            time.sleep(0.02)
    monkeypatch.setattr(host_module, "prepare", blocking)
    host = host_module.Host(tmp_path, 8765, False)
    holder["host"] = host
    host.start()
    assert started.wait(2)
    began = time.perf_counter()
    host.close()
    assert time.perf_counter() - began < 2
    assert host.server is None
    assert host.thread is not None and not host.thread.is_alive()
