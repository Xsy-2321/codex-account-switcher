package main

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

// These small interfaces keep account handling independently testable with
// fabricated credentials. Production encryption uses Windows DPAPI.
type protector interface {
	Protect([]byte) ([]byte, error)
	Unprotect([]byte) ([]byte, error)
}

type manager struct {
	workHome     string
	personalHome string
	dataRoot     string
	crypto       protector
}

type authRecord struct {
	Updated time.Time `json:"last_refresh"`
	Mode    string    `json:"auth_mode"`
	Tokens  struct {
		IDToken      string `json:"id_token"`
		AccountID    string `json:"account_id"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	} `json:"tokens"`
}

func readRegular(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > 1<<20 {
		return nil, errors.New("登录文件不是预期的普通文件")
	}
	return os.ReadFile(path)
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".codex-switch-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // only the individual temporary file created above
	if err = f.Chmod(0o600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
