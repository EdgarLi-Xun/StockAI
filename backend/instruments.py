# 管理证券身份、产品交易规则和官方核验证据，缺失证据时阻止候选准入。
from __future__ import annotations

import json
import re
from datetime import datetime, timedelta
from urllib.parse import urlsplit

from pydantic import BaseModel, ConfigDict, Field, field_validator

from . import db, trading_status
from .config import now, timestamp

GOLD_REFERENCE_INSTRUMENTS = (
    ("SGE", "AU99.99", "上金所 Au99.99", "metal"),
    ("SH", "518880", "华安黄金 ETF", "etf"),
)
DISCLOSURE_UNVERIFIED = "官方公告未能完成核验"
METAL_LINKED_SECURITIES = {
    "SH:601899": "紫金矿业", "SH:600547": "山东黄金", "SH:600489": "中金黄金",
    "SZ:000603": "盛达资源", "SZ:002716": "湖南白银", "SZ:000426": "兴业银锡",
    "SH:518880": "华安黄金 ETF",
}

# 定义最小申报量、数量步长、报价单位、涨跌幅及结算周期。
class Rules(BaseModel):
    model_config = ConfigDict(extra="forbid")
    lot_size: int = Field(100, ge=1, le=100000)
    quantity_step: int = Field(100, ge=1, le=100000)
    price_tick: str = "0.01"
    settlement_days: int = Field(1, ge=0, le=1)
    limit_pct: float = Field(0.1, gt=0, le=0.5)
    verified: bool = False
    source_url: str = ""

    # 校验最小报价单位为有限正数，避免非法价格精度。
    @field_validator("price_tick")
    @classmethod
    def tick_valid(cls, v):
        from decimal import Decimal
        d = Decimal(v)
        if not d.is_finite() or d <= 0 or d > 1:
            raise ValueError("价格步长不合法")
        return str(d)


# 约束添加证券时可提交的身份字段和自选分组。
class InstrumentInput(BaseModel):
    model_config = ConfigDict(extra="forbid")
    symbol: str = Field(min_length=1, max_length=24)
    market: str = "SZ"
    name: str = Field("待核验", min_length=1, max_length=80)
    asset_class: str = "stock"
    group_name: str = Field("我的自选", max_length=40)

    # 规范化证券代码并限制字符范围。
    @field_validator("symbol")
    @classmethod
    def symbol_valid(cls, value):
        if not re.fullmatch(r"[A-Za-z0-9._/-]+", value):
            raise ValueError("证券代码格式错误")
        return value.upper()

    # 仅接受已支持的市场标识。
    @field_validator("market")
    @classmethod
    def market_valid(cls, value):
        if value not in {"SH", "SZ", "HK", "US", "FX", "SHFE", "SGE", "FUND"}:
            raise ValueError("不支持的市场")
        return value

    # 仅接受已支持的证券资产类别。
    @field_validator("asset_class")
    @classmethod
    def asset_valid(cls, value):
        if value not in {"stock", "etf", "index", "fund", "metal", "future"}:
            raise ValueError("不支持的资产类别")
        return value


# 验证证据链接来自允许的官方域名，防止相似域名冒充。
def official_url(url: str) -> bool:
    if not isinstance(url,str):
        return False
    try:
        p = urlsplit(url)
    except ValueError:
        return False
    host = (p.hostname or "").lower()
    return p.scheme == "https" and p.username is None and p.password is None and any(host == h or host.endswith("." + h) for h in ("sse.com.cn", "szse.cn", "cninfo.com.cn", "sge.com.cn", "shfe.com.cn"))


def official_status_url(url):
    if not official_url(url):
        return False
    hostname = urlsplit(url).hostname
    return any(hostname == h or hostname.endswith("." + h) for h in ("sse.com.cn", "szse.cn", "cninfo.com.cn"))


def name_risk(name):
    code=name.strip().upper()
    if re.match(r"^(?:S)?\*?ST",code):
        return "st"
    if code.startswith("退市") or code.endswith("退"):
        return "warning"
    return None


def review_evidence(previous,supplied,status):
    keys=("listing_url","status_url","announcement_url")
    if not isinstance(supplied,dict) or not all(official_url(supplied.get(k)) for k in keys) or not isinstance(supplied.get("review_note"),str) or not supplied["review_note"].strip():
        raise ValueError("需要三项官方 HTTPS 证据及人工核验结论")
    if previous.get("exchange_delisting") and status!="delisted":
        raise ValueError("证券仍在交易所终止上市记录中，请先同步核对是否重新上市")
    evidence={k:previous[k] for k in ("exchange_delisting","exchange_listing_date","disclosure_check","disclosure_failure","trading_status_events") if k in previous}
    if evidence.get("trading_status_events"):
        evidence["manual_trading_status_at"] = timestamp()
    return {**evidence,**{k:supplied[k] for k in (*keys,"review_note")}}


def disclosure_unverified(item, at):
    evidence = item.get("evidence", {})
    failure = evidence.get("disclosure_failure")
    if not failure:
        previous = evidence.get("disclosure_check", {})
        if not previous.get("unread_status_notices"):
            return False
        failure = previous
    failed_at = trading_status.parse_local(failure.get("started_at") or failure.get("fetched_at"))
    verified_at = trading_status.parse_local(item.get("verified_at"))
    return bool(failed_at and failed_at <= at and (not verified_at or not failed_at < verified_at <= at))


# 按市场与代码生成稳定标识，新增或恢复证券的自选状态。
def add(item: InstrumentInput):
    ident = f"{item.market}:{item.symbol}"
    if item.market in {"SH", "SZ", "FUND"} and not re.fullmatch(r"\d{6}", item.symbol):
        raise ValueError("境内证券代码须为六位数字")
    rules = Rules(price_tick="0.001" if item.asset_class == "etf" else "0.01")
    db.execute("""INSERT INTO instruments(id,symbol,market,name,asset_class,group_name,rules_json)
        VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET watched=1,group_name=excluded.group_name""",
        (ident, item.symbol, item.market, item.name, item.asset_class, item.group_name, rules.model_dump_json()))
    return get(ident)


# 查询指定证券并解析规则和核验证据，不存在时明确报错。
def get(ident: str) -> dict:
    row = db.one("SELECT * FROM instruments WHERE id=?", (ident,))
    if not row:
        raise ValueError("证券不存在")
    row["rules"] = json.loads(row.pop("rules_json"))
    row["evidence"] = json.loads(row.pop("evidence_json"))
    trading_status.apply_status_view(row, now())
    return row


# 汇总交易状态、风险标记、产品规则及证据时效的准入障碍。
def risk_reasons(item: dict, at: datetime | None = None) -> list[str]:
    at = at or now()
    errors = []
    if item["market"] not in {"SH", "SZ"} or item["asset_class"] not in {"stock", "etf"}:
        errors.append("仅供观察，不支持普通模拟买入")
    if item["status"] != "active":
        errors.append({"unknown": "交易状态未核验", "suspended": "停牌", "delisted": "已退市"}.get(item["status"], "交易状态不允许买入"))
    elif trading_status.scheduled_halt(item, at):
        errors.append("今日已有官方公告安排停牌")
    if item["risk_flag"] != "clear" or name_risk(item["name"]):
        errors.append("风险警示或公告尚未核验")
    if disclosure_unverified(item, at):
        errors.append(DISCLOSURE_UNVERIFIED)
    if not item["verified_at"]:
        errors.append("缺少风险核验时间")
    else:
        try:
            verified = datetime.fromisoformat(item["verified_at"])
        except (TypeError,ValueError):
            verified = None
        if verified is None or verified.tzinfo is None or verified > at or at - verified > timedelta(hours=db.settings().max_risk_age_hours):
            errors.append("风险核验已过期或时间无效")
    evidence = item.get("evidence", {})
    if not all(official_url(evidence.get(k, "")) for k in ("listing_url", "status_url", "announcement_url")):
        errors.append("缺少上市、停复牌或公告的官方核验证据")
    if not item["rules"].get("verified") or not official_url(item["rules"].get("source_url", "")):
        errors.append("产品交易规则未核验")
    return list(dict.fromkeys(errors))


# 校验官方来源和规则字段后更新证券的核验状态。
def verify(ident: str, payload: dict):
    get(ident)
    if payload.get("status") not in {"active", "suspended", "delisted", "unknown"}:
        raise ValueError("交易状态不合法")
    if payload.get("risk_flag") not in {"clear", "st", "warning", "unknown"}:
        raise ValueError("风险标记不合法")
    evidence = payload.get("evidence", {})
    rules = Rules.model_validate(payload["rules"])
    if not rules.verified or not official_url(rules.source_url):
        raise ValueError("需要核验后的产品交易规则及官方来源")
    name = str(payload.get("name", "")).strip()[:80]
    if not name:
        raise ValueError("需要最新官方名称")
    ts = timestamp()
    with db.connection() as c:
        c.execute("BEGIN IMMEDIATE")
        previous=json.loads(c.execute("SELECT evidence_json FROM instruments WHERE id=?",(ident,)).fetchone()["evidence_json"])
        evidence=review_evidence(previous,evidence,payload["status"])
        c.execute("UPDATE instruments SET name=?,status=?,risk_flag=?,verified_at=?,source_url=?,rules_json=?,evidence_json=? WHERE id=?", (name, payload["status"], payload["risk_flag"], ts, evidence["listing_url"], rules.model_dump_json(), db.dumps(evidence), ident))
        c.execute("INSERT INTO risk_events(instrument_id,event_type,severity,title,source_url,verified_at,payload_json) VALUES(?,?,?,?,?,?,?)", (ident, "manual_official_review", "info" if payload["risk_flag"] == "clear" else "warning", evidence["review_note"][:500], evidence["announcement_url"], ts, db.dumps(payload)))
    return get(ident)


# 返回 PRD 初版 43 项研究清单，供本地初始化和桌面/公网按需导入共用。
def initial_watchlist_items() -> list[InstrumentInput]:
    groups = {
        "原有自选": "603126:中材节能 601111:中国国航 002571:德力股份 000875:吉电股份 600115:中国东航 000911:南宁糖业 600121:郑州煤电 601939:建设银行 600804:鹏博士 600900:长江电力 600540:新赛股份 000425:徐工机械 601328:交通银行 000903:云内动力",
        "贵金属关联": " ".join(f"{ident.split(':')[1]}:{name}" for ident, name in METAL_LINKED_SECURITIES.items() if ident != "SH:518880"),
        "其他观察": "601601:中国太保 600519:贵州茅台 600031:三一重工 002284:亚太股份 000702:正虹科技 002173:创新医疗",
        "场内ETF": "159330:ETF名称待核验 159337:ETF名称待核验 159692:ETF名称待核验 159992:ETF名称待核验 159599:ETF名称待核验",
    }
    items: list[InstrumentInput] = []
    for group, text in groups.items():
        for pair in text.split():
            sym, name = pair.split(":")
            items.append(InstrumentInput(symbol=sym, market="SH" if sym.startswith("6") else "SZ", name=name, group_name=group, asset_class="etf" if group == "场内ETF" else "stock"))
    extras = [("SH", "000001", "上证指数", "index", "市场指数"), ("SZ", "399001", "深证成指", "index", "市场指数"), ("SZ", "399006", "创业板指", "index", "市场指数"), ("HK", "00700", "腾讯控股（历史名称）", "stock", "海外观察"), ("US", "AAPL", "苹果", "stock", "海外观察"), ("FX", "XAUUSD", "伦敦金现货", "metal", "黄金白银"), ("FX", "XAGUSD", "伦敦银现货", "metal", "黄金白银"), ("SHFE", "AU0", "沪金主力连续", "future", "黄金白银"), ("SHFE", "AG0", "沪银主力连续", "future", "黄金白银")]
    extras += [("FUND", code, "场外基金名称待核验", "fund", "场外观察") for code in ("009047", "003591", "013965")]
    for market, sym, name, asset, group in extras:
        items.append(InstrumentInput(symbol=sym, market=market, name=name, asset_class=asset, group_name=group))
    return items


# 初始化内置观察证券清单，保持重复执行时不新增重复记录。
def seed():
    if db.one("SELECT id FROM instruments LIMIT 1"):
        return
    for item in initial_watchlist_items():
        add(item)


def seed_metal_references(connection):
    references = [*GOLD_REFERENCE_INSTRUMENTS]
    references.extend((*ident.split(":"), name, "stock") for ident, name in METAL_LINKED_SECURITIES.items() if ident != "SH:518880")
    for market, symbol, name, asset in references:
        rules = Rules(price_tick="0.001" if asset == "etf" else "0.01")
        connection.execute("""INSERT OR IGNORE INTO instruments
            (id,symbol,market,name,asset_class,group_name,watched,rules_json) VALUES(?,?,?,?,?,'',0,?)""",
                           (f"{market}:{symbol}", symbol, market, name, asset, rules.model_dump_json()))
