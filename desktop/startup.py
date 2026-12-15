"""Manage optional per-user Windows logon autostart into the system tray."""
from __future__ import annotations

import os
from pathlib import Path
import sys

RUN_SUBKEY = r"Software\Microsoft\Windows\CurrentVersion\Run"
VALUE_NAME = "StockAI"


def startup_command(executable: str | Path | None = None, *, frozen: bool | None = None, root: Path | None = None) -> str:
    """Build the command launched at Windows logon so scheduled research tasks keep running."""
    is_frozen = getattr(sys, "frozen", False) if frozen is None else frozen
    exe = Path(executable or sys.executable).resolve()
    if is_frozen:
        return f'"{exe}" --tray'
    if exe.name.lower() == "python.exe":
        pythonw = exe.with_name("pythonw.exe")
        if pythonw.is_file():
            exe = pythonw
    script = (Path(root) if root else Path(__file__).resolve().parents[1]) / "stockai_desktop.py"
    return f'"{exe}" "{script}" --tray'


def _winreg(reg=None):
    if reg is not None:
        return reg
    if os.name != "nt":
        return None
    import winreg
    return winreg


def is_enabled(reg=None) -> bool:
    api = _winreg(reg)
    if api is None:
        return False
    try:
        with api.OpenKey(api.HKEY_CURRENT_USER, RUN_SUBKEY, 0, api.KEY_READ) as key:
            value, _ = api.QueryValueEx(key, VALUE_NAME)
            return bool(str(value).strip())
    except OSError:
        return False


def set_enabled(enabled: bool, *, executable: str | Path | None = None, reg=None, frozen: bool | None = None, root: Path | None = None) -> bool:
    api = _winreg(reg)
    if api is None:
        raise RuntimeError("开机登录自启仅支持 Windows 当前用户")
    with api.CreateKeyEx(api.HKEY_CURRENT_USER, RUN_SUBKEY, 0, api.KEY_SET_VALUE) as key:
        if enabled:
            api.SetValueEx(key, VALUE_NAME, 0, api.REG_SZ, startup_command(executable, frozen=frozen, root=root))
        else:
            try:
                api.DeleteValue(key, VALUE_NAME)
            except FileNotFoundError:
                pass
    return bool(enabled)
