//go:build windows

package desktop

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	credTypeGeneric         = 1
	credPersistLocalMachine = 2
	errNotFound             = windows.Errno(1168)
)

type winCredential struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        windows.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

var (
	advapi32DLL = windows.NewLazySystemDLL("advapi32.dll")
	procCredWr  = advapi32DLL.NewProc("CredWriteW")
	procCredRd  = advapi32DLL.NewProc("CredReadW")
	procCredDel = advapi32DLL.NewProc("CredDeleteW")
	procCredFr  = advapi32DLL.NewProc("CredFree")
)

// SavedLogin holds an email and password retrieved from Windows Credential Manager.
type SavedLogin struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// LoginVault stores per-Windows-user login autofill credentials in Windows Credential Manager
// using the exact same TargetName and UTF-16-LE encoding as desktop/credentials.py.
type LoginVault struct {
	Target string
}

// NewLoginVault constructs a scoped Credential Manager vault.
func NewLoginVault(scope string) (*LoginVault, error) {
	if scope == "" {
		return nil, errors.New("缺少登录记录范围")
	}
	sum := sha256.Sum256([]byte(scope))
	return &LoginVault{Target: "StockAI/Login/" + hex.EncodeToString(sum[:])}, nil
}

// Save stores email and UTF-16-LE encoded password in Windows Credential Manager.
func (v *LoginVault) Save(email, password string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || len(email) > 254 || strings.ContainsRune(email, 0) || len([]rune(password)) < 12 || len([]rune(password)) > 200 {
		return errors.New("账号或密码格式不正确")
	}
	targetPtr, err := syscall.UTF16PtrFromString(v.Target)
	if err != nil {
		return err
	}
	commentPtr, _ := syscall.UTF16PtrFromString("StockAI 登录自动填充")
	userPtr, err := syscall.UTF16PtrFromString(email)
	if err != nil {
		return err
	}
	u16 := utf16.Encode([]rune(password))
	blob := make([]byte, len(u16)*2)
	for i, code := range u16 {
		blob[i*2] = byte(code)
		blob[i*2+1] = byte(code >> 8)
	}
	var blobPtr *byte
	if len(blob) > 0 {
		blobPtr = &blob[0]
	}
	cred := winCredential{
		Type:               credTypeGeneric,
		TargetName:         targetPtr,
		Comment:            commentPtr,
		CredentialBlobSize: uint32(len(blob)),
		CredentialBlob:     blobPtr,
		Persist:            credPersistLocalMachine,
		UserName:           userPtr,
	}
	r1, _, callErr := procCredWr.Call(uintptr(unsafe.Pointer(&cred)), 0)
	if r1 == 0 {
		return callErr
	}
	return nil
}

// Read fetches the saved login from Windows Credential Manager, returning (nil, nil) if absent.
func (v *LoginVault) Read() (*SavedLogin, error) {
	targetPtr, err := syscall.UTF16PtrFromString(v.Target)
	if err != nil {
		return nil, err
	}
	var ptr *winCredential
	r1, _, callErr := procCredRd.Call(
		uintptr(unsafe.Pointer(targetPtr)),
		uintptr(credTypeGeneric),
		0,
		uintptr(unsafe.Pointer(&ptr)),
	)
	if r1 == 0 {
		if callErr == errNotFound {
			return nil, nil
		}
		return nil, callErr
	}
	defer procCredFr.Call(uintptr(unsafe.Pointer(ptr)))

	if ptr.CredentialBlobSize > 2560 || ptr.CredentialBlobSize%2 != 0 {
		return nil, errors.New("登录记录格式不正确")
	}
	raw := unsafe.Slice(ptr.CredentialBlob, ptr.CredentialBlobSize)
	u16 := make([]uint16, len(raw)/2)
	for i := range u16 {
		u16[i] = uint16(raw[i*2]) | uint16(raw[i*2+1])<<8
	}
	email := ""
	if ptr.UserName != nil {
		email = windows.UTF16PtrToString(ptr.UserName)
	}
	return &SavedLogin{
		Email:    email,
		Password: string(utf16.Decode(u16)),
	}, nil
}

// Clear removes the saved credential from Windows Credential Manager (idempotent if missing).
func (v *LoginVault) Clear() error {
	targetPtr, err := syscall.UTF16PtrFromString(v.Target)
	if err != nil {
		return err
	}
	r1, _, callErr := procCredDel.Call(
		uintptr(unsafe.Pointer(targetPtr)),
		uintptr(credTypeGeneric),
		0,
	)
	if r1 == 0 && callErr != errNotFound {
		return callErr
	}
	return nil
}
