"""One persistent workspace and one IPv4 service for desktop and browser clients."""
from __future__ import annotations

import hashlib
import ipaddress
import json
import os
from pathlib import Path
import shutil
import socket
import stat
import subprocess
import sys
import threading
import time
import urllib.request
from urllib.parse import urlsplit

DEFAULT_OLLAMA_URL = "http://127.0.0.1:11434"


def discard_http_cache(cache: Path) -> None:
    """删除桌面页面的 HTTP 缓存。不触碰登录存储，也不把版本号写进缓存文件。"""
    if not cache.exists():
        return
    def unlock(function, path, _error):
        os.chmod(path, stat.S_IWRITE)
        function(path)
    shutil.rmtree(cache, onexc=unlock)


def prepare_page_cache(profile, cache: Path) -> None:
    """启动前清掉上一轮页面缓存，并停止把页面壳再写入磁盘缓存。"""
    discard_http_cache(cache)
    cache.mkdir(parents=True, exist_ok=True)
    profile.setCachePath(str(cache))
    profile.setHttpCacheType(type(profile).HttpCacheType.NoCache)


def workspace_path(explicit=None):
    if explicit:return Path(explicit).resolve()
    base=Path(os.environ.get("LOCALAPPDATA",Path.home()/"AppData/Local"))
    return base/"StockAI"/"workspace"


def configure_home(home):
    home.mkdir(parents=True,exist_ok=True)
    os.environ["STOCKAI_DATA_DIR"]=str(home/"data")
    os.environ["PYTHONUTF8"]="1"


def instance_id(home):
    return hashlib.sha256(os.path.normcase(str(home.resolve())).encode()).hexdigest()[:24]


def health(port):
    try:
        opener=urllib.request.build_opener(urllib.request.ProxyHandler({}))
        with opener.open(f"http://127.0.0.1:{port}/api/health",timeout=.5) as response:return json.load(response)
    except Exception:return None


def choose_port(preferred=8765):
    for port in range(preferred,min(preferred+30,65536)):
        try:
            with socket.socket() as s:
                if sys.platform=="win32":s.setsockopt(socket.SOL_SOCKET,socket.SO_EXCLUSIVEADDRUSE,1)
                s.bind(("0.0.0.0",port))
            return port
        except OSError:continue
    raise RuntimeError("本机服务端口均被占用，请关闭不使用的 StockAI 实例后重试")


def local_origins(port,lan_enabled):
    """Trust concrete addresses of this machine, never a wildcard Host/Origin."""
    if not lan_enabled:
        return (f"http://localhost:{port}",)
    from backend.cloud.config import PRIVATE_LAN
    addresses={"127.0.0.1"}
    try:
        for info in socket.getaddrinfo(socket.gethostname(),None,socket.AF_INET,socket.SOCK_STREAM):
            address=ipaddress.IPv4Address(info[4][0])
            if any(address in network for network in PRIVATE_LAN):
                addresses.add(str(address))
    except OSError:pass
    return tuple(f"http://{address}:{port}" for address in ["localhost",*sorted(addresses)])


def read_lan(control):
    from backend.cloud.config import lan_networks
    try:
        value=json.loads((control/"desktop-lan.json").read_text(encoding="utf-8"))
        return lan_networks(value) if value else ()
    except (OSError,ValueError):
        return ()


def save_lan(control,enabled,networks):
    from backend.cloud.config import lan_networks
    from backend.cloud.crypto import atomic_private
    if type(enabled) is not bool:
        raise ValueError("请明确启用或关闭局域网访问")
    configured=lan_networks(networks) if enabled else ()
    atomic_private(control/"desktop-lan.json",json.dumps(configured).encode("utf-8"))
    return configured


def validate_local_ollama_url(value):
    if not isinstance(value,str) or not value.strip():
        raise ValueError("请填写本机 Ollama HTTP 地址，例如 http://127.0.0.1:11434")
    cleaned=value.strip()
    parsed=urlsplit(cleaned)
    try:
        port=parsed.port
    except ValueError:
        raise ValueError("Ollama 端口无效") from None
    if (
        parsed.scheme!="http"
        or (parsed.hostname or "").lower() not in {"127.0.0.1","localhost","::1"}
        or parsed.username or parsed.password
        or parsed.path not in {"","/"}
        or parsed.query or parsed.fragment
        or (port is not None and not 1<=port<=65535)
    ):
        raise ValueError("仅允许本机、不含凭据的 Ollama HTTP 地址（127.0.0.1 / localhost）")
    return cleaned.rstrip("/")


def read_ollama_url(control):
    try:
        value=json.loads((control/"desktop-ollama.json").read_text(encoding="utf-8"))
        return validate_local_ollama_url(value.get("url") if isinstance(value,dict) else value)
    except (OSError,ValueError):
        return DEFAULT_OLLAMA_URL


def save_ollama_url(control,url):
    from backend.cloud.crypto import atomic_private
    cleaned=validate_local_ollama_url(url)
    atomic_private(control/"desktop-ollama.json",json.dumps({"url":cleaned}).encode("utf-8"))
    return cleaned


def local_config(home,port,background=True):
    from backend.config import ROOT
    from backend.cloud.config import CloudConfig
    tools=ROOT/"tools"
    if not tools.exists():tools=ROOT/".tmp/tools/age"
    identity=home/"secrets/backup-identity.txt"
    recipient=""
    if identity.is_file():
        recipient=next((line.split(":",1)[1].strip() for line in identity.read_text().splitlines() if line.startswith("# public key:")),"")
    control=home/"control"
    networks=read_lan(control)
    return CloudConfig(data=home/"data",erasures=control,key_file=home/"secrets/keys.json",public_url=f"http://127.0.0.1:{port}",dev=True,desktop_mode=True,desktop_instance=instance_id(home),desktop_origins=local_origins(port,bool(networks)),desktop_lan_networks=networks,background=background,ollama_url=read_ollama_url(control),ollama_enabled=True,age_bin=str(tools/"age.exe"),age_recipient=recipient)


def startup_profile(home,stage,started):
    """STOCKAI_STARTUP_PROFILE=1 时把单个阶段耗时追加到工作区 desktop.log。"""
    if os.environ.get("STOCKAI_STARTUP_PROFILE")!="1":
        return
    try:
        path=Path(home)/"desktop.log"
        with path.open("a",encoding="utf-8") as handle:
            handle.write(f"startup_profile {stage} {time.perf_counter()-started:.3f}\n")
    except OSError:
        pass


def prepare(home):
    """Never reconstruct missing authority for an already prepared workspace."""
    from backend.cloud.crypto import Keyring,atomic_private
    from backend.cloud.lifecycle import ErasureJournal,ProcessLock
    from backend.cloud.store import Store
    cfg=local_config(home,8765,False)
    with ProcessLock(home/"control/service.lock"):
        database=cfg.data/"stockai.sqlite3"
        if not cfg.key_file.exists():
            if database.exists():raise RuntimeError("本机主密钥缺失，请恢复完整工作区，不能重建密钥")
            Keyring.create(cfg.key_file)
        keys=Keyring(cfg.key_file);store=Store(cfg).initialize();journal=ErasureJournal(store,keys)
        if (home/'control/upgrades/history.jsonl').exists():
            from backend.upgrades.manager import Manager
            from backend.upgrades.runner import Runner
            from backend.cloud import VERSION
            manager=Manager(cfg,keys,component='desktop',version=VERSION,form='exe' if getattr(sys,'frozen',False) else 'source',store=store)
            manager.recover(Runner(manager))
        if not journal.path.exists() and not journal.head.exists():
            if store.one("SELECT value FROM cloud_meta WHERE key='desktop_prepared'") or store.one("SELECT id FROM users LIMIT 1"):
                raise RuntimeError("本机删除权威记录缺失，请恢复完整工作区")
            journal.create()
        journal.verify()
        store.execute("INSERT OR IGNORE INTO cloud_meta VALUES('desktop_prepared','1')")
        identity=home/"secrets/backup-identity.txt"
        keygen=Path(cfg.age_bin).with_name("age-keygen.exe")
        # 第一次生成本机离线备份身份；旧身份缺失时不伪造为同一份密钥。
        marker=home/"control/backup-identity-created"
        if not identity.exists() and not marker.exists() and keygen.is_file():
            flags={"creationflags":subprocess.CREATE_NO_WINDOW} if sys.platform=="win32" else {}
            result=subprocess.run([str(keygen)],capture_output=True,timeout=15,**flags)
            if result.returncode:raise RuntimeError("本机备份身份生成失败")
            atomic_private(identity,result.stdout);atomic_private(marker,b"1")
        from backend.cloud.store import mark_boot_schema
        mark_boot_schema(cfg.data)


class Host:
    def __init__(self,home,preferred=8765,background=True):
        self.home=home;self.port=choose_port(preferred);self.url=f"http://127.0.0.1:{self.port}"
        self.background=background;self.server=None;self.thread=None;self.error=None
        self._stop=threading.Event();self._server_lock=threading.Lock()

    def start(self):
        def run():
            try:self._boot()
            except BaseException as exc:self.error=exc
        self.thread=threading.Thread(target=run,name="stockai-local-service",daemon=True);self.thread.start()
        return self

    def _boot(self):
        if self._stop.is_set():
            return
        started=time.perf_counter()
        try:
            prepare(self.home)
        finally:
            startup_profile(self.home,"prepare",started)
        if self._stop.is_set():
            return
        import uvicorn
        from backend.public_app import create_app
        cfg=local_config(self.home,self.port,self.background)
        started=time.perf_counter()
        try:
            app=create_app(cfg)
        finally:
            startup_profile(self.home,"create_app",started)
        if self._stop.is_set():
            return
        bind_host="0.0.0.0" if cfg.desktop_lan_networks else "127.0.0.1"
        server=uvicorn.Server(uvicorn.Config(app,host=bind_host,port=self.port,workers=1,proxy_headers=False,loop="asyncio",http="h11",ws="none",lifespan="on",access_log=False,log_level="warning",log_config=None))
        with self._server_lock:
            if self._stop.is_set():
                return
            self.server=server
        if self._stop.is_set():
            server.should_exit=True
        server.run()

    def ready(self):
        value=health(self.port)
        return bool(value and value.get("edition")=="desktop-local" and value.get("instance")==instance_id(self.home))

    def wait(self,seconds=45,process_events=None):
        until=time.monotonic()+seconds
        while time.monotonic()<until:
            if self._stop.is_set():return
            if self.error:raise RuntimeError("本机服务启动失败，请查看工作区的 desktop.log") from self.error
            if self.ready():return
            if self.thread and not self.thread.is_alive():
                if self.error:raise RuntimeError("本机服务启动失败，请查看工作区的 desktop.log") from self.error
                raise RuntimeError("本机服务启动失败，请查看工作区的 desktop.log")
            if process_events:process_events()
            time.sleep(.05)
        raise RuntimeError("本机服务启动超时，请查看工作区的 desktop.log")

    def close(self):
        self._stop.set()
        with self._server_lock:
            server=self.server
        if server:server.should_exit=True
        if self.thread:self.thread.join(timeout=8)
