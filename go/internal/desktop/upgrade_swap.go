package desktop

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// InstallDir returns the canonical per-user Windows desktop installation directory.
func InstallDir() string {
	base := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil {
			base = filepath.Join(home, "AppData", "Local")
		}
	}
	return filepath.Join(base, "Programs", "StockAI")
}

// InstallExe returns the canonical installed StockAI.exe path.
func InstallExe() string {
	return filepath.Join(InstallDir(), "StockAI.exe")
}

// SilentInstall extracts a verified Inno Setup EXE into stagingDir without launching the app.
func SilentInstall(setupPath, stagingDir string) error {
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return err
	}
	cmd := exec.Command(setupPath, "/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/CURRENTUSER", "/DIR="+stagingDir)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("静默安装校验失败: %w", err)
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "StockAI.exe")); err != nil {
		return fmt.Errorf("静默安装未产生 StockAI.exe: %w", err)
	}
	return nil
}

// ScheduleSwap spawns a detached PowerShell swap script that replaces InstallDir with stagingDir
// once parentPID exits, rolling back automatically on move failure, then launches the new binary.
func ScheduleSwap(parentPID int, stagingDir string, restartArgs []string) error {
	if runtime.GOOS != "windows" {
		return fmt.Errorf("自动替换仅支持 Windows")
	}
	if _, err := os.Stat(filepath.Join(stagingDir, "StockAI.exe")); err != nil {
		return fmt.Errorf("暂存的桌面程序不存在: %w", err)
	}
	live := InstallDir()
	folder := filepath.Dir(stagingDir)
	backup := filepath.Join(folder, "previous-app")
	argFile := filepath.Join(folder, "restart-args.txt")
	script := filepath.Join(folder, "swap.ps1")

	args := append([]string(nil), restartArgs...)
	hasReplace := false
	for _, a := range args {
		if a == "--replace-instance" {
			hasReplace = true
			break
		}
	}
	if !hasReplace {
		args = append(args, "--replace-instance")
	}
	if err := os.WriteFile(argFile, []byte(strings.Join(args, "\n")), 0o600); err != nil {
		return err
	}
	ps := strings.Join([]string{
		"param([int]$Parent,[string]$Staging,[string]$Live,[string]$Backup,[string]$Exe,[string]$ArgFile)",
		"Wait-Process -Id $Parent -ErrorAction SilentlyContinue",
		"$deadline = (Get-Date).AddSeconds(90)",
		"while ($true) {",
		"  Start-Sleep -Seconds 1",
		"  if (Test-Path -LiteralPath $Backup) { Remove-Item -LiteralPath $Backup -Recurse -Force -ErrorAction SilentlyContinue }",
		"  $moved = $false",
		"  $done = $false",
		"  try {",
		"    if (Test-Path -LiteralPath $Live) { Move-Item -LiteralPath $Live -Destination $Backup -ErrorAction Stop; $moved = $true }",
		"    Move-Item -LiteralPath $Staging -Destination $Live -ErrorAction Stop",
		"    $done = $true",
		"  } catch {",
		"    if ($moved -and -not (Test-Path -LiteralPath $Live) -and (Test-Path -LiteralPath $Backup)) { Move-Item -LiteralPath $Backup -Destination $Live -ErrorAction SilentlyContinue }",
		"  }",
		"  if ($done -and (Test-Path -LiteralPath $Exe)) { break }",
		"  if ((Get-Date) -gt $deadline) { exit 1 }",
		"}",
		"$lines = @()",
		"if (Test-Path -LiteralPath $ArgFile) { $lines = @(Get-Content -LiteralPath $ArgFile -Encoding UTF8) }",
		"if ($lines.Count -gt 0) { Start-Process -FilePath $Exe -ArgumentList $lines } else { Start-Process -FilePath $Exe }",
		"if (Test-Path -LiteralPath $Backup) { Remove-Item -LiteralPath $Backup -Recurse -Force -ErrorAction SilentlyContinue }",
	}, "\n") + "\n"
	if err := os.WriteFile(script, []byte(ps), 0o600); err != nil {
		return err
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script,
		fmt.Sprintf("%d", parentPID), stagingDir, live, backup, filepath.Join(live, "StockAI.exe"), argFile)
	return cmd.Start()
}
