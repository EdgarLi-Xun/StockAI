"""Regression tests for initial-PRD feature parity in desktop/cloud modes."""
from __future__ import annotations

import json
import os
import subprocess
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

from backend import instruments, research
from backend.cloud import market, models, workspace
from backend.cloud.auth import Auth
from backend.cloud.crypto import Keyring
from backend.cloud.lifecycle import ErasureJournal
from backend.cloud.store import Store, json_text, stamp
from backend.instruments import InstrumentInput
from backend.public_app import create_app
from desktop import application, host, startup


PASSWORD = "CorrectHorseBatteryStaple!2026"


def setup_desktop_store(tmp_path):
    cfg = host.local_config(tmp_path, 8892, False)
    store = Store(cfg).initialize()
    keys = Keyring.create(cfg.key_file)
    ErasureJournal(store, keys).create()
    uid = Auth(store, keys).create_admin("owner@example.test", PASSWORD)
    return cfg, store, keys, uid


def csrf(client):
    value = client.get("/api/auth/csrf").json()["csrf_token"]
    client.headers.update({"Origin": str(client.base_url).rstrip("/"), "X-CSRF-Token": value})


def test_initial_watchlist_items_contains_all_43_prd_entries():
    items = instruments.initial_watchlist_items()
    assert len(items) == 43
    ids = {f"{item.market}:{item.symbol}" for item in items}
    assert len(ids) == 43
    for required in ("SH:600519", "SZ:159330", "HK:00700", "US:AAPL", "FUND:009047", "SH:000001", "SZ:399006", "FX:XAUUSD"):
        assert required in ids


def test_observation_only_budget_guard_and_fund_nav_fallback(tmp_path):
    _, store, _, uid = setup_desktop_store(tmp_path)
    market.add_watch(store, uid, InstrumentInput(symbol="00700", market="HK", name="腾讯控股", asset_class="stock", group_name="海外"))
    market.add_watch(store, uid, InstrumentInput(symbol="AAPL", market="US", name="Apple", asset_class="stock", group_name="海外"))
    market.add_watch(store, uid, InstrumentInput(symbol="161005", market="FUND", name="富国天惠", asset_class="fund", group_name="基金"))
    market.add_watch(store, uid, InstrumentInput(symbol="600000", market="SH", name="浦发银行", asset_class="stock", group_name="A股"))

    ts = stamp()
    store.execute(
        "INSERT INTO bars(instrument_id,timeframe,ts,open,high,low,close,volume,amount,adjustment,source,source_url,fetched_at,quality,metadata_json) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        ("HK:00700", "1d", "2026-04-01T16:00:00+08:00", 380.0, 390.0, 378.0, 385.0, 1000000, 385000000, "none", "test", "https://example.test/hk", ts, "valid", "{}"),
    )
    store.execute(
        "INSERT INTO bars(instrument_id,timeframe,ts,open,high,low,close,volume,amount,adjustment,source,source_url,fetched_at,quality,metadata_json) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        ("SH:600000", "1d", "2026-04-01T15:00:00+08:00", 8.0, 8.2, 7.9, 8.1, 1000000, 8100000, "none", "test", "https://example.test/sh", ts, "valid", "{}"),
    )
    store.execute(
        "INSERT INTO market_quotes(instrument_id,payload_json) VALUES(?,?)",
        (
            "FUND:161005",
            json_text(
                {
                    "id": "FUND:161005",
                    "name": "富国天惠",
                    "price": 2.3456,
                    "quote_time": "2026-04-01T20:00:00+08:00",
                    "fetched_at": ts,
                    "source": "东方财富基金净值",
                    "source_url": "https://fund.eastmoney.com/161005.html",
                    "currency": "CNY",
                    "unit": "净值",
                    "kind": "nav",
                }
            ),
        ),
    )

    rows = {r["id"]: r for r in market.watch_rows(store, uid)}
    assert rows["HK:00700"]["observation_only"] is True
    assert rows["HK:00700"]["budget"] is None
    assert rows["HK:00700"]["exclusion_reasons"] == ["仅供独立观察，不参与普通模拟候选"]

    assert rows["US:AAPL"]["observation_only"] is True
    assert rows["US:AAPL"]["budget"] is None

    assert rows["FUND:161005"]["observation_only"] is True
    assert rows["FUND:161005"]["budget"] is None
    assert rows["FUND:161005"]["quote"]["price"] == pytest.approx(2.3456)
    assert rows["FUND:161005"]["quote"]["kind"] == "nav"

    assert rows["SH:600000"]["observation_only"] is False
    assert rows["SH:600000"]["budget"] is not None
    assert rows["SH:600000"]["budget"]["within_budget"] is True


def test_seed_preset_watch_preserves_existing_custom_settings(tmp_path):
    _, store, _, uid = setup_desktop_store(tmp_path)
    market.add_watch(store, uid, InstrumentInput(symbol="600519", market="SH", name="贵州茅台", asset_class="stock", group_name="我的核心"))
    store.execute(
        "UPDATE user_watchlist SET pinned=1,cost_price='1500',quantity=100 WHERE user_id=? AND instrument_id='SH:600519'",
        (uid,),
    )

    first = market.seed_preset_watch(store, uid)
    assert first == {"added": 42, "existing": 1, "total": 43}

    kept = store.one("SELECT group_name,pinned,cost_price,quantity FROM user_watchlist WHERE user_id=? AND instrument_id='SH:600519'", (uid,))
    assert kept["group_name"] == "我的核心"
    assert kept["pinned"] == 1
    assert kept["cost_price"] == "1500"
    assert kept["quantity"] == 100

    second = market.seed_preset_watch(store, uid)
    assert second == {"added": 0, "existing": 43, "total": 43}


def test_facts_and_markdown_report_render_auxiliary_announcements_and_simulation(tmp_path):
    _, store, _, uid = setup_desktop_store(tmp_path)
    market.add_watch(store, uid, InstrumentInput(symbol="161005", market="FUND", name="富国天惠", asset_class="fund", group_name="基金"))
    market.add_watch(store, uid, InstrumentInput(symbol="AAPL", market="US", name="Apple", asset_class="stock", group_name="海外"))
    ts = stamp()
    store.execute(
        "INSERT INTO market_quotes(instrument_id,payload_json) VALUES(?,?)",
        (
            "FUND:161005",
            json_text(
                {
                    "id": "FUND:161005",
                    "name": "富国天惠",
                    "price": 2.41,
                    "quote_time": "2026-04-02T20:00:00+08:00",
                    "fetched_at": ts,
                    "source": "东方财富基金净值",
                    "source_url": "https://fund.eastmoney.com/161005.html",
                    "currency": "CNY",
                    "unit": "净值",
                    "kind": "nav",
                }
            ),
        ),
    )

    facts = workspace.facts(store, uid, "full")
    aux = {row["instrument_id"]: row for row in facts["auxiliary_markets"]}
    assert aux["FUND:161005"]["price"] == pytest.approx(2.41)
    assert aux["FUND:161005"]["source_ids"]
    assert aux["US:AAPL"]["status"] == "unavailable"
    assert aux["US:AAPL"]["price"] is None

    # Populate standard report envelope fields + full-mode archives and verify markdown rendering
    facts.update(
        {
            "model": "rules-only",
            "snapshot_id": "snap-test-1",
            "summary": "今日无合格模拟候选",
            "market_context": "测试上下文",
            "risk_notes": ["费用为模拟假设"],
            "announcements": [
                {"instrument_id": "SH:600000", "title": "年度分红预案公告", "verified_at": "2026-04-02T09:00:00+08:00", "source_url": "https://www.sse.com.cn/disclosure/1"}
            ],
            "simulation": {
                "accounts": [{"name": "主模拟账户", "initial_cash": 10000.0, "equity": 10200.5, "cash": 9200.5, "pnl": 200.5, "positions": [{"instrument_id": "SH:600000", "quantity": 100}]}],
                "recent_fills": [{"filled_at": "2026-04-01T10:00:00+08:00", "instrument_id": "SH:600000", "side": "buy", "quantity": 100, "fill_price": 8.1, "fees": 5.0}],
            },
            "backtests": [
                {
                    "instrument_id": "SH:600000",
                    "strategy_version": "ma-cross-next-open/2.0.0",
                    "validated": True,
                    "summary": {"return_pct": 5.2, "max_drawdown_pct": 1.8},
                    "out_of_sample": {"metrics": {"return_pct": 2.1}},
                }
            ],
        }
    )

    md = research.markdown_report(facts)
    assert "## 辅助市场观察" in md
    assert "FUND:161005" in md and "2.41" in md
    assert "US:AAPL" in md and "未取得有效观察行情" in md
    assert "### 官方公告归档" in md and "年度分红预案公告" in md
    assert "### 模拟交易档案" in md and "主模拟账户" in md and "模拟成交 SH:600000" in md
    assert "样本外收益 2.1%" in md


def test_gpu_vram_guard_and_ollama_health_probe(monkeypatch):
    # Free VRAM < 2048 MB triggers GPU_LOW_MEMORY
    monkeypatch.setattr(
        models.subprocess,
        "run",
        lambda *a, **kw: SimpleNamespace(returncode=0, stdout="1024\n512\n"),
    )
    with pytest.raises(models.ModelError) as exc:
        models.check_local_gpu_vram()
    assert exc.value.code == "GPU_LOW_MEMORY"

    # Free VRAM >= 2048 MB passes
    monkeypatch.setattr(
        models.subprocess,
        "run",
        lambda *a, **kw: SimpleNamespace(returncode=0, stdout="6144\n"),
    )
    models.check_local_gpu_vram()

    # Missing nvidia-smi is gracefully ignored
    def missing(*a, **kw):
        raise FileNotFoundError("nvidia-smi")

    monkeypatch.setattr(models.subprocess, "run", missing)
    models.check_local_gpu_vram()

    # local_ollama_health parses /api/tags payload
    class FakeConn:
        def __init__(self, host, port, timeout=3):
            self.host, self.port = host, port

        def request(self, method, path):
            assert method == "GET" and path == "/api/tags"

        def getresponse(self):
            payload = json.dumps({"models": [{"name": "qwen3-14b-16k:latest"}, {"name": "llama3:latest"}]}).encode()
            return SimpleNamespace(status=200, read=lambda n: payload)

        def close(self):
            pass

    monkeypatch.setattr(models.http.client, "HTTPConnection", FakeConn)
    ok = models.local_ollama_health("http://127.0.0.1:11434", "qwen3-14b-16k:latest")
    assert ok["available"] is True
    assert ok["model_installed"] is True
    assert "qwen3-14b-16k:latest" in ok["models"]

    missing_model = models.local_ollama_health("http://127.0.0.1:11434", "not-installed:latest")
    assert missing_model["available"] is True
    assert missing_model["model_installed"] is False


def test_desktop_ollama_url_validation_and_persistence(tmp_path):
    control = tmp_path / "control"
    assert host.read_ollama_url(control) == host.DEFAULT_OLLAMA_URL
    saved = host.save_ollama_url(control, "http://localhost:11435/")
    assert saved == "http://localhost:11435"
    assert host.read_ollama_url(control) == "http://localhost:11435"
    assert host.local_config(tmp_path, 8899, False).ollama_url == "http://localhost:11435"

    for bad in (
        "https://127.0.0.1:11434",
        "http://192.168.1.5:11434",
        "http://example.com:11434",
        "http://user:pass@127.0.0.1:11434",
        "http://127.0.0.1:11434/api",
        "http://127.0.0.1:11434?x=1",
    ):
        with pytest.raises(ValueError):
            host.validate_local_ollama_url(bad)


def test_windows_startup_helper_command_and_registry_adapter(tmp_path):
    exe = tmp_path / "StockAI.exe"
    exe.write_bytes(b"")
    assert startup.startup_command(exe, frozen=True) == f'"{exe.resolve()}" --tray'
    py = tmp_path / "python.exe"
    pyw = tmp_path / "pythonw.exe"
    py.write_bytes(b"")
    pyw.write_bytes(b"")
    cmd = startup.startup_command(py, frozen=False, root=tmp_path)
    assert str(pyw.resolve()) in cmd and "stockai_desktop.py" in cmd and cmd.endswith("--tray")

    class FakeKey:
        def __init__(self, store):
            self.store = store

        def __enter__(self):
            return self

        def __exit__(self, *args):
            return False

    class FakeWinReg:
        HKEY_CURRENT_USER = object()
        KEY_READ = 1
        KEY_SET_VALUE = 2
        REG_SZ = 1

        def __init__(self):
            self.values = {}

        def OpenKey(self, root, subkey, reserved, access):
            assert subkey == startup.RUN_SUBKEY
            return FakeKey(self.values)

        def CreateKeyEx(self, root, subkey, reserved, access):
            assert subkey == startup.RUN_SUBKEY
            return FakeKey(self.values)

        def QueryValueEx(self, key, name):
            if name not in key.store:
                raise FileNotFoundError(name)
            return key.store[name], self.REG_SZ

        def SetValueEx(self, key, name, reserved, kind, value):
            key.store[name] = value

        def DeleteValue(self, key, name):
            if name not in key.store:
                raise FileNotFoundError(name)
            del key.store[name]

    fake_reg = FakeWinReg()
    assert startup.is_enabled(reg=fake_reg) is False
    startup.set_enabled(True, executable=exe, frozen=True, reg=fake_reg)
    assert startup.is_enabled(reg=fake_reg) is True
    assert fake_reg.values[startup.VALUE_NAME].endswith("--tray")
    startup.set_enabled(False, reg=fake_reg)
    assert startup.is_enabled(reg=fake_reg) is False
    # Disabling again is idempotent
    startup.set_enabled(False, reg=fake_reg)
    assert startup.is_enabled(reg=fake_reg) is False


def test_desktop_cli_routing_and_restore_identity_autofill(tmp_path, monkeypatch):
    setup_desktop_store(tmp_path)
    identity = tmp_path / "secrets" / "backup-identity.txt"
    identity.parent.mkdir(parents=True, exist_ok=True)
    identity.write_text("AGE-SECRET-KEY-TEST\n", encoding="utf-8")

    captured = {}

    def fake_cli(argv):
        captured["argv"] = list(argv)
        captured["data_dir"] = os.environ.get("STOCKAI_CLOUD_DATA_DIR")
        captured["erasures"] = os.environ.get("STOCKAI_ERASURE_DIR")

    monkeypatch.setattr("backend.cloud.cli.main", fake_cli)
    before = os.environ.get("STOCKAI_CLOUD_DATA_DIR")
    application.run_desktop_cli(["--data-dir", str(tmp_path), "restore", "--id", "bk-1"])
    assert captured["argv"] == ["restore", "--id", "bk-1", "--identity", str(identity)]
    assert captured["data_dir"] == str((tmp_path / "data").resolve())
    assert captured["erasures"] == str((tmp_path / "control").resolve())
    assert os.environ.get("STOCKAI_CLOUD_DATA_DIR") == before


def test_desktop_api_preset_watchlist_and_local_ollama_endpoints(tmp_path, monkeypatch):
    cfg, _, _, _ = setup_desktop_store(tmp_path)
    monkeypatch.setattr(
        models,
        "local_ollama_health",
        lambda url, model=None: {
            "url": url,
            "available": True,
            "models": ["qwen3-14b-16k:latest"],
            "model_installed": model in (None, "qwen3-14b-16k:latest"),
            "message": "本机 Ollama 正常（检测到 1 个模型）",
        },
    )
    with TestClient(create_app(cfg), base_url=cfg.public_url, client=("127.0.0.1", 41234)) as c:
        csrf(c)
        logged = c.post("/api/auth/login", json={"email": "owner@example.test", "password": PASSWORD})
        assert logged.status_code == 200
        c.headers["X-CSRF-Token"] = c.cookies[cfg.csrf_cookie]

        # Preset watchlist endpoint
        seeded = c.post("/api/me/watchlist/preset")
        assert seeded.status_code == 200
        assert seeded.json() == {"added": 43, "existing": 0, "total": 43}

        # Desktop Ollama GET & POST
        info = c.get("/api/desktop/ollama")
        assert info.status_code == 200
        assert info.json()["available"] is True

        bad = c.post("/api/desktop/ollama", json={"url": "https://evil.example:11434"})
        assert bad.status_code == 400

        updated = c.post("/api/desktop/ollama", json={"url": "http://localhost:11436"})
        assert updated.status_code == 200
        assert updated.json()["url"] == "http://localhost:11436"

        # Configure default local Ollama profile and check /api/me/model/health
        prof = c.post("/api/me/model-profiles", json={"name": "本机模型", "provider": "ollama", "model": "qwen3-14b-16k:latest"})
        assert prof.status_code == 200
        c.post("/api/me/model-profiles/default", json={"id": prof.json()["id"]})

        health = c.get("/api/me/model/health")
        assert health.status_code == 200
        body = health.json()
        assert body["available"] is True
        assert body["provider"] == "ollama"
        assert body["url"] == "http://localhost:11436"

        secret = "strata-local-key"
        monkeypatch.setattr(
            models,
            "local_openai_health",
            lambda url, model=None, api_key=None: {
                "url": url,
                "available": True,
                "models": ["qwen4-35b-a3b"],
                "model_installed": model in (None, "qwen4-35b-a3b"),
                "message": "本机 OpenAI 兼容服务就绪",
            },
        )
        rejected = c.post("/api/desktop/local-openai", json={"url": "http://10.1.1.8:8080/v1", "api_key": secret})
        assert rejected.status_code == 400
        assert secret not in rejected.text
        probed = c.post("/api/desktop/local-openai", json={"url": "http://localhost:8080", "api_key": secret})
        assert probed.status_code == 200
        assert probed.json()["models"] == ["qwen4-35b-a3b"]
        assert secret not in probed.text
        created = c.post(
            "/api/me/model-profiles",
            json={"name": "Strata Compact", "provider": "local_openai", "model": "qwen4-35b-a3b", "base_url": "http://127.0.0.1:8080/v1", "api_key": secret},
        )
        assert created.status_code == 200, created.text
        assert created.json()["base_url"] == "http://127.0.0.1:8080/v1"
        assert secret not in created.text
        c.post("/api/me/model-profiles/default", json={"id": created.json()["id"]})
        local_health = c.get("/api/me/model/health")
        assert local_health.status_code == 200
        assert local_health.json()["provider"] == "local_openai"
        assert local_health.json()["available"] is True
        assert local_health.json()["model"] == "qwen4-35b-a3b"
        assert secret not in local_health.text
