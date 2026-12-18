"""Append-only HMAC state and independent anchor, not part of a business checkpoint."""
import copy
import hashlib
import hmac
import json
import os
from pathlib import Path
import threading
from backend.cloud.crypto import atomic_private
from backend.cloud.lifecycle import ProcessLock
from backend.sync.protocol import canonical


# 同一进程里后创建的 State 可以接过尚未过期的验签结果，避免启动时把同一份历史再扫一遍。
_LIVE={};_LIVE_LOCK=threading.Lock()


class State:
    def __init__(self,folder,key):
        self.folder=Path(folder);self.folder.mkdir(parents=True,exist_ok=True);self.key=key;self.lock=threading.RLock()
        self.path=self.folder/'history.jsonl';self.head=self.folder/'anchor.json';self._reload_token=None
        with self._journal():
            if not self.path.exists():
                if self.head.exists():raise RuntimeError('升级状态记录缺失，拒绝重建')
                atomic_private(self.path,b'');self.anchor(0,'')
            self.reload()
        with _LIVE_LOCK:
            _LIVE[(str(self.folder.resolve()),self.key)]=self
    @classmethod
    def reuse(cls,folder,key):
        """文件指纹仍与上次完整验签一致时，返回同一进程里的 State。"""
        folder=Path(folder).resolve()
        with _LIVE_LOCK:
            inst=_LIVE.get((str(folder),key))
        if inst is None:
            return None
        with inst.lock,inst._journal():
            if inst._reload_token_current():
                return inst
        return None
    def _disk_token(self):
        st=self.path.stat()
        return (self.head.read_bytes(),st.st_mtime_ns,st.st_size)
    def _reload_token_current(self):
        if not hasattr(self,'values') or self._reload_token is None:
            return False
        try:
            return self._reload_token==self._disk_token()
        except OSError:
            return False
    def _remember_token(self):
        try:
            self._reload_token=self._disk_token()
        except OSError:
            self._reload_token=None
    def _journal(self):return ProcessLock(self.folder/'state.lock',wait=True)
    def sign(self,value):return hmac.new(self.key,canonical(value),hashlib.sha256).hexdigest()
    def anchor(self,seq,chain):
        value={'seq':seq,'chain':chain};atomic_private(self.head,canonical({**value,'signature':self.sign(value)}))
    def reload(self):
        if not self.head.exists():raise RuntimeError('升级状态锚点缺失')
        token=self._disk_token()
        # 持锁调用。锚点原文和历史文件大小、时间都没变时，不再逐行验签。
        if self._reload_token==token and hasattr(self,'values'):
            return
        anchor=json.loads(token[0]);signature=anchor.pop('signature')
        if not hmac.compare_digest(signature,self.sign(anchor)):raise RuntimeError('升级锚点签名无效')
        seq=0;chain='';matched=anchor['seq']==0;values={}
        valid_bytes=0;incomplete=False
        with self.path.open('rb') as source:
            for line in source:
                if not line.endswith(b'\n'):incomplete=True;break
                row=json.loads(line);signature=row.pop('signature');seq+=1
                if row['seq']!=seq or row['previous']!=chain or not hmac.compare_digest(signature,self.sign(row)):raise RuntimeError('升级状态链损坏')
                chain=signature;values[row['slot']]=copy.deepcopy(row['value'])
                if seq==anchor['seq'] and chain==anchor['chain']:matched=True
                valid_bytes+=len(line)
        if seq<anchor['seq'] or not matched:raise RuntimeError('升级状态被回退')
        if incomplete:
            # 仅清理没有到达已签名锚点的未提交尾部；完整但无效的记录仍拒绝。
            with self.path.open('r+b') as target:target.truncate(valid_bytes);target.flush();os.fsync(target.fileno())
        if seq>anchor['seq']:self.anchor(seq,chain)
        self.seq,self.chain,self.values=seq,chain,values
        self._remember_token()
    def get(self,slot,default=None):
        with self.lock,self._journal():
            self.reload()
            if slot in self.values:return copy.deepcopy(self.values[slot])
            return copy.deepcopy(default)
    def prefixed(self,prefix):
        with self.lock,self._journal():
            self.reload();return {k:copy.deepcopy(v) for k,v in self.values.items() if k.startswith(prefix)}
    def put(self,slot,value):
        with self.lock,self._journal():
            self.reload()
            # 先复制再比较，避免调用方拿 get() 的结果原地改完后和缓存变成同一个对象。
            incoming=copy.deepcopy(value)
            if self.values.get(slot)==incoming:
                return copy.deepcopy(self.values[slot]) if slot in self.values else copy.deepcopy(incoming)
            row={'seq':self.seq+1,'previous':self.chain,'slot':slot,'value':incoming};signature=self.sign(row)
            with self.path.open('ab') as output:output.write(canonical({**row,'signature':signature})+b'\n');output.flush();os.fsync(output.fileno())
            self.anchor(row['seq'],signature);self.seq,self.chain=row['seq'],signature;self.values[slot]=incoming
            self._remember_token()
        return copy.deepcopy(incoming)
