//go:build !windows

package desktop

import "errors"

// SavedLogin holds an email and password retrieved from the OS credential store.
type SavedLogin struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// LoginVault stub for non-Windows builds.
type LoginVault struct {
	Target string
}

func NewLoginVault(scope string) (*LoginVault, error) {
	if scope == "" {
		return nil, errors.New("缺少登录记录范围")
	}
	return &LoginVault{Target: scope}, nil
}

func (v *LoginVault) Save(email, password string) error {
	return errors.New("仅支持 Windows 凭据管理器")
}

func (v *LoginVault) Read() (*SavedLogin, error) {
	return nil, errors.New("仅支持 Windows 凭据管理器")
}

func (v *LoginVault) Clear() error {
	return errors.New("仅支持 Windows 凭据管理器")
}
