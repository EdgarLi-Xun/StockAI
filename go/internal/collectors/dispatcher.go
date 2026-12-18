package collectors

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

// Mode controls whether the collector dispatcher runs native Go only or falls back to a Python worker.
type Mode int

const (
	// ModeAuto tries Go native first, then falls back to the optional Python worker when configured.
	ModeAuto Mode = iota
	// ModeNativeOnly forbids spawning any Python subprocess (default for slim standalone desktop builds).
	ModeNativeOnly
	// ModePythonOnly routes actions directly to the Python worker subprocess.
	ModePythonOnly
)

// ErrUnsupportedAction indicates a collector action is not implemented in the native Go adapter.
var ErrUnsupportedAction = errors.New("原生采集器暂未内置该动作")

// NativeProvider executes native Go HTTP collection actions.
type NativeProvider interface {
	Collect(ctx context.Context, action string, args map[string]any) ([]RawRow, error)
}

// PythonWorkerConfig configures an optional external Python backend.collector_worker subprocess.
type PythonWorkerConfig struct {
	PythonBin  string   // e.g. ".venv/Scripts/python.exe" or "python"
	WorkDir    string   // repository root containing backend/collector_worker.py
	ModuleArgs []string // optional override args before [action, argsJSON]; defaults to ["-m", "backend.collector_worker"]
}

func (c PythonWorkerConfig) Enabled() bool {
	return strings.TrimSpace(c.PythonBin) != ""
}

// Dispatcher routes collection actions to Go native adapters with optional timeout-isolated Python fallback.
type Dispatcher struct {
	Mode   Mode
	Native NativeProvider
	Python PythonWorkerConfig
}

// NewDispatcher constructs a default Dispatcher using NativeClient.
func NewDispatcher(mode Mode, pyCfg PythonWorkerConfig) *Dispatcher {
	return &Dispatcher{
		Mode:   mode,
		Native: NewNativeClient(nil),
		Python: pyCfg,
	}
}

// Call executes action with args under timeout, returning normalized RawRow slices without fabricating data.
func (d *Dispatcher) Call(ctx context.Context, action string, args map[string]any, timeout time.Duration) ([]RawRow, error) {
	if args == nil {
		args = map[string]any{}
	}
	if timeout <= 0 {
		timeout = 25 * time.Second
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	allowEmpty := action == "announcements" || action == "sse_suspensions"

	if d.Mode == ModePythonOnly {
		return d.callPython(callCtx, action, args, allowEmpty)
	}

	var nativeErr error
	if d.Native != nil {
		rows, err := d.Native.Collect(callCtx, action, args)
		if err == nil {
			if len(rows) == 0 && !allowEmpty {
				nativeErr = fmt.Errorf("%s 返回空数据或运行失败", action)
			} else {
				return rows, nil
			}
		} else {
			nativeErr = err
		}
	} else {
		nativeErr = ErrUnsupportedAction
	}

	// Do not fall back when the caller explicitly cancelled the context.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if d.Mode == ModeAuto && d.Python.Enabled() {
		pyRows, pyErr := d.callPython(callCtx, action, args, allowEmpty)
		if pyErr == nil {
			return pyRows, nil
		}
		if errors.Is(nativeErr, ErrUnsupportedAction) {
			return nil, pyErr
		}
		return nil, fmt.Errorf("原生采集：%v；Python 回退：%v", nativeErr, pyErr)
	}

	if errors.Is(nativeErr, ErrUnsupportedAction) {
		return nil, fmt.Errorf("%s 未配置 Python 采集回退器，且原生适配器暂未覆盖", action)
	}
	return nil, nativeErr
}

func (d *Dispatcher) callPython(ctx context.Context, action string, args map[string]any, allowEmpty bool) ([]RawRow, error) {
	if !d.Python.Enabled() {
		return nil, errors.New("未配置 Python 采集回退器")
	}
	rawArgs, err := core.CompactJSON(args)
	if err != nil {
		return nil, err
	}
	cmdArgs := d.Python.ModuleArgs
	if len(cmdArgs) == 0 {
		cmdArgs = []string{"-m", "backend.collector_worker"}
	}
	fullArgs := append(append([]string{}, cmdArgs...), action, string(rawArgs))
	cmd := exec.CommandContext(ctx, d.Python.PythonBin, fullArgs...)
	if d.Python.WorkDir != "" {
		cmd.Dir = d.Python.WorkDir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	outBytes := bytes.TrimSpace(stdout.Bytes())
	if len(outBytes) == 0 {
		if runErr != nil {
			return nil, fmt.Errorf("%s 未返回标准数据（%v）", action, runErr)
		}
		return nil, fmt.Errorf("%s 返回空数据或运行失败", action)
	}

	// Check for {"error": "..."} envelope first.
	var errObj map[string]any
	if err := core.DecodeJSONUseNumber(outBytes, &errObj); err == nil {
		if msg, ok := errObj["error"].(string); ok && msg != "" {
			return nil, errors.New(msg)
		}
	}

	var rows []RawRow
	if err := core.DecodeJSONUseNumber(outBytes, &rows); err != nil {
		code := 0
		if runErr != nil {
			var exitErr *exec.ExitError
			if errors.As(runErr, &exitErr) {
				code = exitErr.ExitCode()
			}
		}
		return nil, fmt.Errorf("%s 未返回标准数据（采集进程退出 %d）", action, code)
	}
	if runErr != nil || (len(rows) == 0 && !allowEmpty) {
		return nil, fmt.Errorf("%s 返回空数据或运行失败", action)
	}
	return rows, nil
}
