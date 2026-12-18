"""Export cross-language golden test vectors from the Python baseline for Go verification."""
from __future__ import annotations

import base64
import hashlib
import json
import sys
import tempfile
from datetime import date, timedelta
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey

from backend import ai, backtest, budget, db
from backend.cloud import auth, crypto, experiments
from backend.config import Fees, STRATEGY_VERSION
from backend.sync import protocol as sync_protocol
from backend.upgrades import trust as upgrade_trust


OUT_DIR = ROOT / "go" / "testdata" / "golden"


def build_crypto_vectors() -> dict:
    canonical_cases = [
        {"name": "basic_unicode_and_html", "input": {"z": 1, "a": "中文<script>&\"'test", "m": [True, False, None, 0, -42]}},
        {"name": "nested_sort", "input": {"b": {"2": "two", "1": "one", "a": {"k": "v"}}, "a": []}},
        {"name": "numbers", "input": {"int": 100, "float_frac": 12.34, "float_zero": 0.0, "neg": -0.05}},
        {"name": "empty", "input": {}},
    ]
    canonical_out = []
    for case in canonical_cases:
        raw = sync_protocol.canonical(case["input"])
        canonical_out.append({
            "name": case["name"],
            "input": case["input"],
            "canonical": raw.decode("utf-8"),
            "digest": sync_protocol.digest(case["input"]),
        })

    key1 = bytes(range(1, 33))
    key2 = bytes(range(33, 65))
    with tempfile.TemporaryDirectory() as tmp:
        key_path = Path(tmp) / "keys.json"
        key_path.write_text(
            json.dumps({
                "active": 2,
                "keys": {
                    "1": base64.b64encode(key1).decode(),
                    "2": base64.b64encode(key2).decode(),
                },
            }),
            encoding="utf-8",
        )
        kr = crypto.Keyring(key_path)
        sealed = kr.seal(
            "sk-test-中文-secret-<&>",
            site="site_abc123",
            user="user_001",
            resource="profile_001",
            purpose="model_credential",
        )
        sig_v1 = kr.sign("erasure:user_001:1", version=1)
        sig_v2 = kr.sign("erasure:user_001:2", version=2)

    sync_space = "space_12345678"
    sync_payload = {"id": "op_12345678", "name": "自选<测试>&1", "count": 3, "active": True}
    sync_sealed = sync_protocol.seal(
        {1: key1, 2: key2},
        sync_space,
        sync_payload,
        kind="object",
        generation=2,
    )

    seed = bytes(range(100, 132))
    priv = Ed25519PrivateKey.from_private_bytes(seed)
    pub_entry = upgrade_trust.public_key(priv)
    keyid = sync_protocol.digest(pub_entry)
    root_signed = {
        "_type": "stockai-root/1",
        "version": 1,
        "expires": "2099-12-31T23:59:59+00:00",
        "keys": {keyid: pub_entry},
        "roles": {
            "root": {"keyids": [keyid], "threshold": 1},
            "releases": {"keyids": [keyid], "threshold": 1},
        },
    }
    root_envelope = upgrade_trust.sign(root_signed, [priv])
    release_signed = {
        "_type": "stockai-release/1",
        "component": "desktop",
        "platform": "windows",
        "architecture": "amd64",
        "form": "exe",
        "channel": "stable",
        "sequence": 1,
        "version": "3.2.30",
        "minimum_source": "3.2.0",
        "expires": "2099-12-31T23:59:59+00:00",
        "accepts": {"schema": [1, 2], "api": [1], "sync": [1]},
        "provides": {"schema": 2, "api": 1, "sync": 1},
        "migration": "none",
        "rollback": {"supported": True},
        "package": {
            "url": "https://example.com/StockAI-3.2.30-Setup.exe",
            "size": 12345678,
            "sha256": "a" * 64,
        },
    }
    release_envelope = upgrade_trust.sign(release_signed, [priv])

    password_plain = "StockAI-Test-Pass-2026!"
    password_hash = auth.hash_password(password_plain)

    import hmac as std_hmac
    hub_anchor_val = {"seq": 7, "chain": "b" * 64}
    hub_hmac = std_hmac.new(key1, sync_protocol.canonical(hub_anchor_val), hashlib.sha256).hexdigest()

    return {
        "canonical_cases": canonical_out,
        "keyring": {
            "key1_b64": base64.b64encode(key1).decode(),
            "key2_b64": base64.b64encode(key2).decode(),
            "active": 2,
            "plaintext": "sk-test-中文-secret-<&>",
            "site": "site_abc123",
            "user": "user_001",
            "resource": "profile_001",
            "purpose": "model_credential",
            "sealed_envelope": sealed,
            "sign_v1_input": "erasure:user_001:1",
            "sign_v1_hex": sig_v1,
            "sign_v2_input": "erasure:user_001:2",
            "sign_v2_hex": sig_v2,
        },
        "sync_protocol": {
            "key1_b64": base64.b64encode(key1).decode(),
            "key2_b64": base64.b64encode(key2).decode(),
            "space": sync_space,
            "kind": "object",
            "generation": 2,
            "payload": sync_payload,
            "sealed_json": sync_sealed.decode("utf-8"),
        },
        "ed25519_trust": {
            "seed_b64": base64.b64encode(seed).decode(),
            "public_key": pub_entry,
            "keyid": keyid,
            "root_envelope": root_envelope,
            "release_envelope": release_envelope,
        },
        "argon2": {
            "password": password_plain,
            "phc_hash": password_hash,
            "wrong_password": "StockAI-Wrong-Pass-2026!",
        },
        "hub_hmac": {
            "key_b64": base64.b64encode(key1).decode(),
            "value": hub_anchor_val,
            "signature_hex": hub_hmac,
        },
    }


def make_synthetic_bars(count: int, *, verified: bool, include_events: bool, start_price: float = 5.0) -> list[dict]:
    bars = []
    cur_date = date(2024, 1, 2)
    price = start_price
    idx = 0
    while len(bars) < count:
        if cur_date.weekday() >= 5:
            cur_date += timedelta(days=1)
            continue
        # Deterministic wave so fast/slow MA crosses multiple times and triggers stop-loss.
        phase = idx % 24
        if phase < 8:
            delta = 0.08
        elif phase < 14:
            delta = -0.11
        elif phase < 20:
            delta = 0.09
        else:
            delta = -0.06
        open_p = round(max(1.5, price), 2)
        close_p = round(max(1.5, open_p + delta), 2)
        high_p = round(max(open_p, close_p) + 0.06, 2)
        low_p = round(max(1.0, min(open_p, close_p) - 0.06), 2)
        volume = 120000.0
        trading_status = "active"
        split_ratio = 1
        cash_dividend = 0.0

        if include_events and idx == 35:
            trading_status = "suspended"
            volume = 0.0
        if include_events and idx == 50:
            split_ratio = 2
            cash_dividend = 0.2
            open_p = round(open_p / 2, 2)
            close_p = round(close_p / 2, 2)
            high_p = round(high_p / 2, 2)
            low_p = round(low_p / 2, 2)

        prev_close = bars[-1]["close"] if bars else open_p
        ref_price = round((prev_close - cash_dividend) / split_ratio, 2) if (split_ratio != 1 or cash_dividend) else prev_close
        upper = round(ref_price * 1.1, 2)
        lower = round(ref_price * 0.9, 2)

        meta = {
            "volume_unit": "share",
            "price_unit": "CNY/share",
            "historical_status_verified": verified,
            "corporate_actions_verified": verified,
            "trading_status": trading_status,
            "risk_flag": "clear",
            "upper_limit": upper,
            "lower_limit": lower,
            "reference_price": ref_price,
        }
        if verified:
            meta["status_source_url"] = "https://www.sse.com.cn/disclosure/listedinfo/announcement/"
            meta["corporate_actions_source_url"] = "https://www.cninfo.com.cn/new/index"
        if split_ratio != 1:
            meta["split_ratio"] = split_ratio
        if cash_dividend:
            meta["cash_dividend"] = cash_dividend

        bars.append({
            "ts": f"{cur_date.isoformat()}T15:00:00+08:00",
            "open": open_p,
            "high": high_p,
            "low": low_p,
            "close": close_p,
            "volume": volume,
            "amount": round(close_p * volume, 2),
            "adjustment": "none",
            "source": "Synthetic Official Fixture",
            "source_url": "https://www.sse.com.cn/market/price/trends/",
            "fetched_at": "2026-01-01T00:00:00+08:00",
            "quality": "valid",
            "metadata": meta,
        })
        price = close_p
        idx += 1
        cur_date += timedelta(days=1)
    return bars


def build_engine_vectors() -> dict:
    fees = Fees()
    stock_rules = {
        "lot_size": 100,
        "quantity_step": 100,
        "price_tick": "0.01",
        "settlement_days": 1,
        "limit_pct": 0.1,
        "verified": True,
        "source_url": "https://www.sse.com.cn/",
    }
    etf_rules = {
        "lot_size": 100,
        "quantity_step": 100,
        "price_tick": "0.001",
        "settlement_days": 0,
        "limit_pct": 0.1,
        "verified": False,
        "source_url": "",
    }

    fee_cases = []
    for asset, side, price, qty, mult in [
        ("stock", "buy", "5.23", 100, 1),
        ("stock", "sell", "5.23", 100, 1),
        ("stock", "sell", "18.75", 1000, 2),
        ("etf", "buy", "1.234", 500, 1),
        ("etf", "sell", "1.234", 500, 0.5),
    ]:
        fee_cases.append({
            "asset": asset,
            "side": side,
            "price": price,
            "quantity": qty,
            "multiplier": mult,
            "result": budget.transaction_fees(price, qty, asset, side, fees, mult),
        })

    budget_cases = []
    for asset, rules, price, cap, qty in [
        ("stock", stock_rules, "4.50", 1000, None),
        ("stock", stock_rules, "9.95", 1000, None),
        ("stock", stock_rules, "9.95", 5000, None),  # tests hard 1000 cap
        ("etf", etf_rules, "1.235", 800, 500),
    ]:
        budget_cases.append({
            "asset": asset,
            "rules": rules,
            "price": price,
            "budget": cap,
            "quantity": qty,
            "result": budget.budget_check(price, rules, asset, fees, cap, qty),
        })

    exec_price_cases = []
    for raw, side, tick, bps in [
        ("5.00", "buy", "0.01", 5),
        ("5.00", "sell", "0.01", 5),
        ("1.234", "buy", "0.001", 5),
        ("1.234", "sell", "0.001", 5),
        ("10.12", "buy", "0.01", 12),
        ("10.12", "sell", "0.01", 12),
    ]:
        exec_price_cases.append({
            "raw": raw,
            "side": side,
            "tick": tick,
            "slippage_bps": bps,
            "expected": str(backtest.executable_price(raw, side, tick, bps)),
        })

    stock_bars = make_synthetic_bars(90, verified=True, include_events=True, start_price=5.2)
    stock_item = {
        "id": "SH:600000",
        "symbol": "600000",
        "market": "SH",
        "name": "测试股票",
        "asset_class": "stock",
        "rules": stock_rules,
    }
    stock_params = backtest.Parameters(
        instrument_id="SH:600000",
        initial_cash=10000,
        fast=5,
        slow=15,
        train_ratio=0.7,
        stop_loss_pct=0.05,
        strict=True,
    )
    stock_eval = backtest.evaluate(stock_bars, stock_params, stock_item, fees, 1000)
    stock_split = int(len(stock_bars) * stock_params.train_ratio)
    stock_bh = {
        "full": experiments.buy_hold(stock_bars, stock_params, stock_item, fees, 1000),
        "in_sample": experiments.buy_hold(stock_bars[:stock_split], stock_params, stock_item, fees, 1000),
        "out_of_sample": experiments.buy_hold(stock_bars, stock_params, stock_item, fees, 1000, stock_split),
    }

    etf_bars = make_synthetic_bars(70, verified=False, include_events=False, start_price=1.85)
    etf_item = {
        "id": "SH:510300",
        "symbol": "510300",
        "market": "SH",
        "name": "测试ETF",
        "asset_class": "etf",
        "rules": etf_rules,
    }
    etf_params = backtest.Parameters(
        instrument_id="SH:510300",
        initial_cash=5000,
        fast=4,
        slow=12,
        train_ratio=0.7,
        stop_loss_pct=0.04,
        strict=False,
    )
    etf_eval = backtest.evaluate(etf_bars, etf_params, etf_item, fees, 1000)
    etf_split = int(len(etf_bars) * etf_params.train_ratio)
    etf_bh = {
        "full": experiments.buy_hold(etf_bars, etf_params, etf_item, fees, 1000),
        "in_sample": experiments.buy_hold(etf_bars[:etf_split], etf_params, etf_item, fees, 1000),
        "out_of_sample": experiments.buy_hold(etf_bars, etf_params, etf_item, fees, 1000, etf_split),
    }

    return {
        "strategy_version": STRATEGY_VERSION,
        "default_fees": fees.model_dump(),
        "fee_cases": fee_cases,
        "budget_cases": budget_cases,
        "executable_price_cases": exec_price_cases,
        "backtest_cases": [
            {
                "name": "stock_strict_verified_with_events",
                "bars": stock_bars,
                "params": stock_params.model_dump(),
                "item": stock_item,
                "fees": fees.model_dump(),
                "budget": 1000,
                "data_hash": hashlib.sha256(db.dumps(stock_bars).encode()).hexdigest(),
                "evaluate": stock_eval,
                "buy_hold": stock_bh,
            },
            {
                "name": "etf_unverified_t0",
                "bars": etf_bars,
                "params": etf_params.model_dump(),
                "item": etf_item,
                "fees": fees.model_dump(),
                "budget": 1000,
                "data_hash": hashlib.sha256(db.dumps(etf_bars).encode()).hexdigest(),
                "evaluate": etf_eval,
                "buy_hold": etf_bh,
            },
        ],
    }


def build_ai_commentary_vectors() -> dict:
    samples = [
        ("短期均线走平，成交偏谨慎，核验证据不足时需持续观察。", True),
        ("REST 接口与 STOCK 分类说明正常，不含违禁表述。", True),
        ("预计目标价 12 元，短期看涨。", False),
        ("全角数字１２３不应出现。", False),
        ("本次预计上涨百分之五。", False),
        ("重仓持有三百股等待反弹。", False),
        ("该标的保证盈利，值得关注。", False),
        ("该股近期有停牌风险。", False),
        ("注意 *ST 标的的流动性波动。", False),
        ("警惕 st 风险警示。", False),
    ]
    out = []
    for text, _ in samples:
        ok = True
        err = ""
        try:
            ai.validate_commentary([text])
        except ValueError as exc:
            ok = False
            err = str(exc)
        out.append({"text": text, "valid": ok, "error": err})
    return {"cases": out}


def main():
    OUT_DIR.mkdir(parents=True, exist_ok=True)
    files = {
        "crypto.json": build_crypto_vectors(),
        "engine.json": build_engine_vectors(),
        "ai_commentary.json": build_ai_commentary_vectors(),
    }
    for name, payload in files.items():
        path = OUT_DIR / name
        path.write_text(json.dumps(payload, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        print(f"wrote {path.relative_to(ROOT)} ({path.stat().st_size} bytes)")


if __name__ == "__main__":
    main()
