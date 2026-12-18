# 管理服务独占锁、独立账号删除账本，以及可恢复的数据目录切换。
"""Durable erasure authority, deliberately stored outside the backup/restore tree."""
from __future__ import annotations

import hashlib
import hmac
import json
import os
import shutil
import sqlite3
import threading
import time
import uuid
from pathlib import Path
from contextlib import contextmanager

from .auth import AuthError,password_matches
from .crypto import atomic_private
from .store import json_text,stamp


# 同一进程内先按锁文件排队，避免 Windows msvcrt 把线程竞争误判成第二个服务。
_LOCKS={};_LOCKS_GUARD=threading.Lock()
# 注销账本在文件指纹未变时复用上一次完整验签结果，避免同一次启动连读两遍。
_JOURNAL_VERIFIED={};_JOURNAL_VERIFIED_GUARD=threading.Lock()


# 通过操作系统文件锁保证服务与离线维护操作互斥。
class ProcessLock:
    # 保存锁文件路径；wait=True 时线程和进程都排队，而不是立刻失败。
    def __init__(self,path,*,wait=False,timeout=8):
        self.path=Path(path);self.file=None;self.wait=wait;self.timeout=timeout;self._local=None

    def _acquire_file(self):
        deadline=time.monotonic()+(self.timeout if self.wait else 0)
        while True:
            self.file=self.path.open("a+b")
            self.file.seek(0);self.file.write(b"0");self.file.flush();self.file.seek(0)
            try:
                if os.name=="nt":
                    import msvcrt
                    msvcrt.locking(self.file.fileno(),msvcrt.LK_NBLCK,1)
                else:
                    import fcntl
                    fcntl.flock(self.file.fileno(),fcntl.LOCK_EX|fcntl.LOCK_NB)
                return
            except OSError:
                self.file.close();self.file=None
                if not self.wait or time.monotonic()>=deadline:
                    raise RuntimeError("另一个服务或离线维护进程仍在使用此数据目录") from None
                time.sleep(0.02)

    # 创建锁文件并获取跨进程独占锁；同进程读者先在内存里排队。
    def __enter__(self):
        self.path.parent.mkdir(parents=True,exist_ok=True)
        key=str(self.path.resolve())
        with _LOCKS_GUARD:self._local=_LOCKS.setdefault(key,threading.RLock())
        if not self._local.acquire(timeout=self.timeout if self.wait else 0):
            self._local=None
            raise RuntimeError("另一个服务或离线维护进程仍在使用此数据目录")
        try:
            self._acquire_file();return self
        except Exception:
            self._local.release();self._local=None;raise

    # 释放操作系统锁、关闭句柄，并让同进程等待者继续。
    def __exit__(self,*args):
        try:
            if self.file:
                self.file.seek(0)
                if os.name=="nt":
                    import msvcrt
                    msvcrt.locking(self.file.fileno(),msvcrt.LK_UNLCK,1)
                else:
                    import fcntl
                    fcntl.flock(self.file.fileno(),fcntl.LOCK_UN)
                self.file.close();self.file=None
        finally:
            if self._local:
                self._local.release();self._local=None


# 在研究备份外保存带签名的删除记录与备份登记，防止恢复已删账号。
class ErasureJournal:
    # 绑定存储和密钥，确定独立账本路径并建立实例锁。
    def __init__(self,store,keys):
        self.store,self.keys=store,keys
        self.path=store.cfg.erasures/"authority.sqlite3"
        self.head=store.cfg.erasures/"erasure-head.json"
        self.lock=threading.RLock()

    # 以独立事务更新权威账本，异常时回滚并关闭连接。
    @contextmanager
    def tx(self):
        c=sqlite3.connect(self.path,timeout=15);c.row_factory=sqlite3.Row
        c.execute("PRAGMA synchronous=FULL");c.execute("BEGIN IMMEDIATE")
        try:
            yield c;c.commit()
        except BaseException:
            c.rollback();raise
        finally:
            c.close()

    # 首次建立账本及签名锚点，避免将缺失的既有账本当作新站点。
    def create(self):
        if self.path.exists() or self.head.exists():
            raise RuntimeError("注销权威记录已存在，不能重建或覆盖")
        self.path.parent.mkdir(parents=True,mode=0o700,exist_ok=True)
        with self.tx() as c:
            c.execute("CREATE TABLE events(seq INTEGER PRIMARY KEY,user_id TEXT NOT NULL UNIQUE,ts TEXT NOT NULL,previous TEXT NOT NULL,signature TEXT NOT NULL,key_version INTEGER NOT NULL)")
            c.execute("CREATE TABLE registry(id TEXT PRIMARY KEY,payload_json TEXT NOT NULL,signature TEXT NOT NULL,key_version INTEGER NOT NULL)")
        self._head(0,"")

    # 将站点、链尾序号和签名写入独立锚点文件，供后续验证是否回退。
    def _head(self,seq,chain):
        value={"site_id":self.store.site_id,"seq":seq,"chain":chain,"key_version":self.keys.active}
        value["signature"]=self.keys.sign(json_text(value))
        atomic_private(self.head,json_text(value).encode())

    def _key_fingerprint(self):
        return tuple((version,hashlib.sha256(material).digest()) for version,material in sorted(self.keys.keys.items()))

    def _fingerprint(self):
        st=self.path.stat()
        return (self.store.site_id,self._key_fingerprint(),self.head.read_bytes(),st.st_mtime_ns,st.st_size)

    def _cached_rows(self,token):
        if token is None:
            return None
        with _JOURNAL_VERIFIED_GUARD:
            cached=_JOURNAL_VERIFIED.get(str(self.path.resolve()))
        if not cached or cached[0]!=token:
            return None
        return [dict(row) for row in cached[1]]

    def _store_rows(self,token,rows):
        if token is None:
            return [dict(row) for row in rows]
        snapshot=[dict(row) for row in rows]
        with _JOURNAL_VERIFIED_GUARD:
            _JOURNAL_VERIFIED[str(self.path.resolve())]=(token,[dict(row) for row in snapshot])
        return [dict(row) for row in snapshot]

    # 逐项校验签名、序号和哈希链，检测破坏或回退。
    def verify(self):
        with self.lock:
            if not self.path.is_file() or not self.head.is_file():
                raise RuntimeError("独立注销权威记录缺失；拒绝启动或恢复，不能从旧备份重建")
            try:
                token=self._fingerprint()
            except OSError:
                token=None
            cached=self._cached_rows(token)
            if cached is not None:
                return cached
            head=json.loads(self.head.read_text(encoding="utf-8"));signature=head.pop("signature")
            if head["site_id"]!=self.store.site_id or not hmac.compare_digest(signature,self.keys.sign(json_text(head),head["key_version"])):
                raise RuntimeError("注销记录的站点或签名校验失败")
            previous="";seq=0;anchor=head["seq"]==0 and head["chain"]==""
            with self.tx() as c:
                rows=[dict(r) for r in c.execute("SELECT * FROM events ORDER BY seq")]
            for r in rows:
                seq+=1
                payload=[self.store.site_id,r["seq"],r["user_id"],r["ts"],r["previous"]]
                if r["seq"]!=seq or r["previous"]!=previous or not hmac.compare_digest(r["signature"],self.keys.sign(json_text(payload),r["key_version"])):
                    raise RuntimeError("注销记录不连续或签名无效")
                previous=r["signature"]
                if seq==head["seq"] and previous==head["chain"]:
                    anchor=True
            if seq<head["seq"] or not anchor:
                raise RuntimeError("注销记录被回退或缺失，拒绝恢复")
            rewritten=False
            if seq>head["seq"]:
                self._head(seq,previous)  # 处理账本已同步落盘、但独立锚点尚未发布时发生的中断。
                rewritten=True
            if rewritten:
                try:
                    token=self._fingerprint()
                except OSError:
                    token=None
            return self._store_rows(token,rows)

    # 在权威删除账本追加账号删除记录，并更新签名锚点。
    def append(self,uid):
        with self.lock:
            rows=self.verify()
            if any(r["user_id"]==uid for r in rows):
                return
            seq=len(rows)+1;previous=rows[-1]["signature"] if rows else "";ts=stamp()
            signature=self.keys.sign(json_text([self.store.site_id,seq,uid,ts,previous]))
            with self.tx() as c:
                c.execute("INSERT INTO events VALUES(?,?,?,?,?,?)",(seq,uid,ts,previous,signature,self.keys.active))
            self._head(seq,signature)

    # 登记备份标识、摘要和统计，作为后续下载恢复的可信清单。
    def register_backup(self,ident,payload):
        encoded=json_text(payload)
        with self.lock,self.tx() as c:
            c.execute("INSERT INTO registry VALUES(?,?,?,?)",(ident,encoded,self.keys.sign(encoded),self.keys.active))

    # 返回经过权威记录管理的备份清单。
    def backups(self):
        with self.tx() as c:
            rows=[dict(r) for r in c.execute("SELECT * FROM registry")]
        out=[]
        for row in rows:
            if not hmac.compare_digest(row["signature"],self.keys.sign(row["payload_json"],row["key_version"])):
                raise RuntimeError("备份注册信息签名无效")
            out.append({"id":row["id"],**json.loads(row["payload_json"])})
        return sorted(out,key=lambda r:r["created_at"],reverse=True)


# 删除指定用户的研究数据和档案，并处理相关隐私记录。
def purge_user(store,uid):
    """Caller holds publication + user locks; safe to repeat after a process crash."""
    with store.tx(immediate=True) as c:
        c.execute("DELETE FROM invitations WHERE created_by=?",(uid,))
        c.execute("UPDATE invitations SET used_by=NULL,revoked_at=COALESCE(revoked_at,?) WHERE used_by=?",(stamp(),uid))
        # 先解除模型版本与凭据间的引用，再级联删除用户数据。
        c.execute("UPDATE model_profile_versions SET credential_id=NULL WHERE profile_id IN(SELECT id FROM model_profiles WHERE user_id=?)",(uid,))
        c.execute("DELETE FROM users WHERE id=?",(uid,))
    for root in ("reports","exports"):
        path=(store.cfg.data/root/uid).resolve()
        if not path.is_relative_to((store.cfg.data/root).resolve()):
            raise RuntimeError("非法的个人目录")
        if path.exists():
            shutil.rmtree(path)


# 重新应用已签名账号删除记录，清除恢复或重启后出现的旧数据。
def reconcile(store,journal):
    rows=journal.verify()
    with store.publish_lock:
        for row in rows:
            with store.user_lock(row["user_id"]):
                purge_user(store,row["user_id"])
    return len(rows)


# 先持久化不可回退的删除意图，再清除用户数据和未完成任务。
def erase(store,journal,actor,password,confirmation):
    if confirmation!="注销并删除我的全部个人数据":
        raise AuthError("CONFIRMATION_REQUIRED","请准确输入注销确认语句")
    row=store.one("SELECT password_hash FROM users WHERE id=?",(actor.id,))
    if not row or not password_matches(row["password_hash"],str(password)):
        raise AuthError("REAUTH_FAILED","密码验证未通过",401)
    # 先提交权威删除标记，再移除会话、个人记录与文件，保证恢复时不会复活账号。
    with store.publish_lock,store.user_lock(actor.id):
        remote_cleanup=None
        if getattr(store,'sync_service',None):
            remote_cleanup=store.sync_service.request_delete(actor.id,'删除我的远端同步资料')
        journal.append(actor.id)
        purge_user(store,actor.id)
        if getattr(store,'sync_service',None):store.sync_service.forget_private(actor.id)
    pending=remote_cleanup and remote_cleanup.get('status')=='pending'
    return {"erased":True,'remote_cleanup':remote_cleanup,"message":"个人数据及可用模型凭据已删除。历史加密备份最多保留30天；恢复时将先执行独立注销记录。"+('远端暂不可达，清理仍在等待，不能视为已删除。' if pending else '')}


# 读取目录切换标记，恢复被中断的替换操作后再允许服务初始化。
def recover_swap(cfg,keys):
    """Resolve an interrupted offline directory switch before opening/initializing the DB."""
    marker=cfg.erasures/"pending-swap.json"
    if not marker.exists():
        return
    value=json.loads(marker.read_text(encoding="utf-8"));signature=value.pop("signature")
    if not hmac.compare_digest(signature,keys.sign(json_text(value),value["key_version"])):
        raise RuntimeError("离线切换记录签名无效，拒绝启动")
    target=Path(value["target"]);old=Path(value["old"]);prepared=Path(value["prepared"])
    if target.resolve()!=cfg.data.resolve() or old.parent.resolve()!=target.parent.resolve() or not old.name.startswith(".stockai-replaced-"+value["site_id"]+"-") or prepared.name!="prepared" or prepared.parent.parent.resolve()!=target.parent.resolve() or not prepared.parent.name.startswith((".stockai-restore-"+value["site_id"]+"-",".stockai-migrate-"+value["site_id"]+"-")):
        raise RuntimeError("离线切换路径校验失败")
    if not target.exists():
        if old.exists():
            old.rename(target)  # 第一次目录重命名已完成而新目录尚未就绪，恢复上一代有效数据。
        else:
            raise RuntimeError("当前和回滚目录均缺失，需要人工恢复")
    elif old.exists():
        if prepared.exists():
            raise RuntimeError("离线切换目录状态不明确，拒绝清理")
        shutil.rmtree(old)  # 已校验的新一代数据目录已经发布，按已完成切换收尾。
    marker.unlink()


# 记录切换阶段并原子替换数据目录，使异常中断后可以回滚。
def directory_swap(store,keys,prepared):
    target=store.cfg.data;old=target.parent/(".stockai-replaced-"+store.site_id+"-"+uuid.uuid4().hex)
    value={"target":str(target.resolve()),"old":str(old.resolve()),"prepared":str(prepared.resolve()),"site_id":store.site_id,"key_version":keys.active}
    value["signature"]=keys.sign(json_text(value));marker=store.cfg.erasures/"pending-swap.json"
    atomic_private(marker,json_text(value).encode())
    target.rename(old)
    try:
        prepared.rename(target)
    except BaseException:
        old.rename(target);marker.unlink(missing_ok=True);raise
    shutil.rmtree(old);marker.unlink()


# 清理遗留的受限明文暂存目录，避免中断后长期保留备份明文。
def clean_staging(store):
    targets=[store.cfg.data/".staging"]
    for prefix in (".stockai-restore-",".stockai-migrate-"):
        targets.extend(store.cfg.data.parent.glob(prefix+store.site_id+"-*"))
    for path in targets:
        resolved=path.resolve()
        if resolved!=path.absolute() or not resolved.is_relative_to(store.cfg.data.parent.resolve()) or not path.is_dir():
            continue
        shutil.rmtree(path)
