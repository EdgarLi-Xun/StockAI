//go:build windows

package desktop

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	pipeAccessDuplex    = 0x00000003
	pipeTypeMessage     = 0x00000004
	pipeReadModeMessage = 0x00000002
	pipeWait            = 0x00000000
	pipeUnlimited       = 255
)

var (
	kernel32Pipe       = windows.NewLazySystemDLL("kernel32.dll")
	procCreatePipe     = kernel32Pipe.NewProc("CreateNamedPipeW")
	procConnectPipe    = kernel32Pipe.NewProc("ConnectNamedPipe")
	procDisconnectPipe = kernel32Pipe.NewProc("DisconnectNamedPipe")
)

// SingleInstance enforces one running desktop UI per workspace using a Windows Named Pipe.
type SingleInstance struct {
	PipeName string
	stopCh   chan struct{}
	closeMu  sync.Mutex
	closed   bool
}

// AcquireSingleInstance tries to notify an existing desktop instance via Named Pipe.
// If another instance is alive, it sends msg (e.g. "activate") and returns (nil, true, nil).
// Otherwise it starts a Named Pipe server that calls onSignal(msg) on future launches.
func AcquireSingleInstance(name, msg string, onSignal func(msg string)) (*SingleInstance, bool, error) {
	pipeName := `\\.\pipe\` + name
	if sendPipeMessage(pipeName, msg) {
		return nil, true, nil
	}

	// Verify we can create the first pipe instance.
	firstHandle, err := createNamedPipe(pipeName)
	if err != nil {
		// Race: another process just created the pipe — try notifying it once more.
		time.Sleep(50 * time.Millisecond)
		if sendPipeMessage(pipeName, msg) {
			return nil, true, nil
		}
		return nil, false, err
	}

	si := &SingleInstance{
		PipeName: pipeName,
		stopCh:   make(chan struct{}),
	}
	go si.serveLoop(firstHandle, onSignal)
	return si, false, nil
}

func (s *SingleInstance) serveLoop(initial windows.Handle, onSignal func(string)) {
	handle := initial
	for {
		r1, _, callErr := procConnectPipe.Call(uintptr(handle), 0)
		connected := r1 != 0 || callErr == windows.ERROR_PIPE_CONNECTED
		select {
		case <-s.stopCh:
			_ = windows.CloseHandle(handle)
			return
		default:
		}
		if connected {
			buf := make([]byte, 256)
			var n uint32
			if err := windows.ReadFile(handle, buf, &n, nil); err == nil && n > 0 {
				line := strings.TrimSpace(string(buf[:n]))
				if line != "" && line != "__shutdown__" && onSignal != nil {
					onSignal(line)
				}
			}
			_, _, _ = procDisconnectPipe.Call(uintptr(handle))
		}
		_ = windows.CloseHandle(handle)

		select {
		case <-s.stopCh:
			return
		default:
		}
		next, err := createNamedPipe(s.PipeName)
		if err != nil {
			return
		}
		handle = next
	}
}

// Close shuts down the Named Pipe listener cleanly.
func (s *SingleInstance) Close() error {
	if s == nil {
		return nil
	}
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	close(s.stopCh)
	s.closeMu.Unlock()
	// Unblock ConnectNamedPipe by sending a dummy shutdown message.
	sendPipeMessage(s.PipeName, "__shutdown__")
	return nil
}

func createNamedPipe(pipeName string) (windows.Handle, error) {
	p, err := syscall.UTF16PtrFromString(pipeName)
	if err != nil {
		return windows.InvalidHandle, err
	}
	r1, _, callErr := procCreatePipe.Call(
		uintptr(unsafe.Pointer(p)),
		pipeAccessDuplex,
		pipeTypeMessage|pipeReadModeMessage|pipeWait,
		pipeUnlimited,
		1024,
		1024,
		500,
		0,
	)
	h := windows.Handle(r1)
	if h == windows.InvalidHandle {
		return windows.InvalidHandle, callErr
	}
	return h, nil
}

func sendPipeMessage(pipeName, msg string) bool {
	p, err := syscall.UTF16PtrFromString(pipeName)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	payload := []byte(strings.TrimSpace(msg) + "\n")
	var written uint32
	if err := windows.WriteFile(h, payload, &written, nil); err != nil {
		return false
	}
	_ = windows.FlushFileBuffers(h)
	return written > 0
}

func readLineLimited(r io.Reader) (string, error) {
	s, err := bufio.NewReader(io.LimitReader(r, 256)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(s), nil
}
