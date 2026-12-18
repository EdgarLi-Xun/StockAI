//go:build !windows

package desktop

// SingleInstance no-op stub for non-Windows platforms.
type SingleInstance struct{}

func AcquireSingleInstance(name, msg string, onSignal func(msg string)) (*SingleInstance, bool, error) {
	return &SingleInstance{}, false, nil
}

func (s *SingleInstance) Close() error { return nil }
