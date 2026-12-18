package core

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var (
	localLockGuard sync.Mutex
	localLocks     = map[string]*chanMutex{}
)

// chanMutex is a channel-based mutex supporting TryLock and timed acquisition.
type chanMutex struct {
	ch chan struct{}
}

func newChanMutex() *chanMutex {
	return &chanMutex{ch: make(chan struct{}, 1)}
}

func (m *chanMutex) acquire(wait bool, timeout time.Duration) bool {
	if !wait {
		select {
		case m.ch <- struct{}{}:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case m.ch <- struct{}{}:
		return true
	case <-timer.C:
		return false
	}
}

func (m *chanMutex) release() {
	select {
	case <-m.ch:
	default:
	}
}

// ProcessLock provides cross-process and intra-process exclusive file locking
// matching backend/cloud/lifecycle.py ProcessLock.
type ProcessLock struct {
	Path    string
	Wait    bool
	Timeout time.Duration
	file    *os.File
	local   *chanMutex
}

var ErrLockBusy = errors.New("另一个服务或离线维护进程仍在使用此数据目录")

// AcquireProcessLock acquires an exclusive lock on path.
func AcquireProcessLock(path string, wait bool, timeout time.Duration) (*ProcessLock, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	localLockGuard.Lock()
	mu, ok := localLocks[abs]
	if !ok {
		mu = newChanMutex()
		localLocks[abs] = mu
	}
	localLockGuard.Unlock()

	if !mu.acquire(wait, timeout) {
		return nil, ErrLockBusy
	}

	pl := &ProcessLock{
		Path:    abs,
		Wait:    wait,
		Timeout: timeout,
		local:   mu,
	}
	if err := pl.acquireFile(); err != nil {
		mu.release()
		return nil, err
	}
	return pl, nil
}

func (p *ProcessLock) acquireFile() error {
	deadline := time.Now().Add(p.Timeout)
	for {
		f, err := os.OpenFile(p.Path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.WriteAt([]byte{'0'}, 0); err != nil {
			_ = f.Close()
			return err
		}
		if err := lockFileNonBlock(f); err == nil {
			p.file = f
			return nil
		}
		_ = f.Close()
		if !p.Wait || time.Now().After(deadline) {
			return ErrLockBusy
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Release releases both the OS file lock and intra-process mutex.
func (p *ProcessLock) Release() error {
	if p == nil {
		return nil
	}
	var retErr error
	if p.file != nil {
		_ = unlockFile(p.file)
		retErr = p.file.Close()
		p.file = nil
	}
	if p.local != nil {
		p.local.release()
		p.local = nil
	}
	return retErr
}
