package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type claims struct {
	Email    string
	Verified bool `json:"email_verified"`
	Sub      string
	Exp      int64
	Auth     struct {
		ID   string `json:"chatgpt_account_id"`
		User string `json:"chatgpt_user_id"`
		Plan string `json:"chatgpt_plan_type"`
	} `json:"https://api.openai.com/auth"`
}

// One email can belong to several ChatGPT accounts (personal and workspaces),
// so a saved copy is identified by Email together with ID.
type account struct {
	Email, ID, Subject, Plan string
	Updated, Expires         time.Time
}

func (a account) title() string {
	if a.Plan == "" {
		return a.Email
	}
	kind := "工作空间"
	switch a.Plan {
	case "free", "go", "plus", "pro":
		kind = "个人"
	}
	return a.Email + " · " + kind + " " + strings.ToUpper(a.Plan[:1]) + a.Plan[1:]
}

func decode(s string, c *claims) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return false
	}
	b, e := base64.RawURLEncoding.DecodeString(parts[1])
	return e == nil && json.Unmarshal(b, c) == nil
}

// Claims identify local files only. Server acceptance is not inferred from JWT contents.
// The workspace comes from the access token. The ID token may name another
// workspace of the same user, so only the user is compared across the two.
func identify(b []byte) (account, error) {
	var r authRecord
	var id, access claims
	if json.Unmarshal(bytes.TrimPrefix(b, []byte{239, 187, 191}), &r) != nil {
		return account{}, errors.New("登录文件无法解析")
	}
	if r.Mode != "chatgpt" {
		return account{}, errors.New("当前不是 ChatGPT 账号登录")
	}
	if r.Tokens.RefreshToken == "" || !decode(r.Tokens.IDToken, &id) || !decode(r.Tokens.AccessToken, &access) || access.Exp <= 0 || r.Updated.IsZero() {
		return account{}, errors.New("登录不完整，可能正在登录或已退出")
	}
	email := strings.ToLower(strings.TrimSpace(id.Email))
	addr, e := mail.ParseAddress(email)
	if e != nil || addr.Address != email || !id.Verified || id.Sub == "" {
		return account{}, errors.New("登录中的邮箱缺失或未验证")
	}
	if r.Tokens.AccountID == "" || access.Auth.ID != r.Tokens.AccountID {
		return account{}, errors.New("登录中的工作空间编号前后不一致")
	}
	if id.Auth.User != "" && access.Auth.User != "" && id.Auth.User != access.Auth.User {
		return account{}, errors.New("登录中的用户信息前后不一致")
	}
	plan := access.Auth.Plan
	if plan == "" && id.Auth.ID == access.Auth.ID {
		plan = id.Auth.Plan
	}
	return account{email, r.Tokens.AccountID, id.Sub, strings.ToLower(plan), r.Updated, time.Unix(access.Exp, 0)}, nil
}
func (m manager) profilePath(email, id string) string {
	return filepath.Join(m.dataRoot, "accounts", fmt.Sprintf("%x.dpapi", sha256.Sum256([]byte(strings.ToLower(email)+"\x00"+id))))
}

// Versions before 2026-12-15 named copies by email only.
func (m manager) legacyPath(email string) string {
	return filepath.Join(m.dataRoot, "accounts", fmt.Sprintf("%x.dpapi", sha256.Sum256([]byte(strings.ToLower(email)))))
}
func (m manager) migrate() error {
	dir := filepath.Join(m.dataRoot, "accounts")
	files, e := os.ReadDir(dir)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	for _, f := range files {
		path := filepath.Join(dir, f.Name())
		if filepath.Ext(path) != ".dpapi" {
			continue
		}
		b, e := m.open(path)
		a, err := identify(b)
		if e != nil || err != nil || path != m.legacyPath(a.Email) {
			continue
		}
		dest := m.profilePath(a.Email, a.ID)
		if _, e = os.Lstat(dest); !os.IsNotExist(e) {
			return errors.New("旧账号副本迁移时发现同名文件，已停止")
		}
		if os.Rename(path, dest) != nil {
			return errors.New("旧账号副本迁移失败")
		}
	}
	return nil
}
func (m manager) open(path string) ([]byte, error) {
	c, e := readRegular(path)
	if e != nil {
		return nil, e
	}
	return m.crypto.Unprotect(c)
}
func (m manager) loadProfile(email, id string) ([]byte, error) {
	b, e := m.open(m.profilePath(email, id))
	if e != nil {
		return nil, e
	}
	a, e := identify(b)
	if e != nil || a.Email != strings.ToLower(email) || a.ID != id {
		return nil, errors.New("已保存的副本与账号不符")
	}
	return b, nil
}
func (m manager) list() ([]account, error) {
	dir := filepath.Join(m.dataRoot, "accounts")
	files, e := os.ReadDir(dir)
	if os.IsNotExist(e) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var out []account
	var issue error
	for _, f := range files {
		if filepath.Ext(f.Name()) != ".dpapi" {
			continue
		}
		path := filepath.Join(dir, f.Name())
		b, err := m.open(path)
		a, err2 := identify(b)
		if err != nil || err2 != nil || m.profilePath(a.Email, a.ID) != path {
			issue = errors.New("有账号副本读取失败")
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].title()+out[i].ID < out[j].title()+out[j].ID })
	return out, issue
}
func (m manager) save(b []byte, allowNew bool) error {
	a, e := identify(b)
	if e != nil {
		return e
	}
	p := m.profilePath(a.Email, a.ID)
	old, e := m.loadProfile(a.Email, a.ID)
	if e == nil {
		prev, _ := identify(old)
		if prev.Subject != a.Subject {
			return errors.New("同一账号对应不同身份，已保留原副本")
		}
		if bytes.Equal(old, b) {
			return nil
		}
		if a.Updated.Before(prev.Updated) {
			return errors.New("已保留更新时间更晚的副本")
		}
	} else if !os.IsNotExist(e) {
		return errors.New("已保存的副本损坏，已保留原文件")
	} else if !allowNew {
		return errors.New("当前账号未登记，请点“保存当前登录 / 添加账号”")
	}
	c, e := m.crypto.Protect(b)
	if e != nil {
		return errors.New("Windows 加密失败")
	}
	if os.MkdirAll(filepath.Dir(p), 0700) != nil || writeAtomic(p, c) != nil {
		return errors.New("保存加密副本失败")
	}
	v, e := m.loadProfile(a.Email, a.ID)
	if e != nil || !bytes.Equal(b, v) {
		return errors.New("副本回读校验失败")
	}
	return nil
}
func (m manager) active() ([]byte, error) { return readRegular(filepath.Join(m.workHome, "auth.json")) }
func (m manager) syncCurrent(add bool) error {
	b, e := m.active()
	if e != nil {
		return errors.New("未读到桌面登录，保留现有副本")
	}
	return m.save(b, add)
}
func (m manager) switchTo(email, id string) (bool, error) {
	target, e := m.loadProfile(email, id)
	if e != nil {
		return false, errors.New("目标账号副本不可用")
	}
	current, e := m.active()
	if e != nil {
		return false, errors.New("无法读取当前登录")
	}
	if e = m.save(current, false); e != nil {
		return false, e
	}
	a, _ := identify(current)
	if a.Email == strings.ToLower(email) && a.ID == id {
		return false, nil
	}
	return true, m.replace(current, target)
}
func (m manager) replace(current, target []byte) error {
	if len(current) > 0 {
		c, e := m.crypto.Protect(current)
		if e != nil {
			return errors.New("加密备份失败")
		}
		dir := filepath.Join(m.dataRoot, "backups")
		if os.MkdirAll(dir, 0700) != nil || writeAtomic(filepath.Join(dir, time.Now().Format("20060102-150405.000000000")+"-switch.dpapi"), c) != nil {
			return errors.New("写入备份失败")
		}
	}
	check, e := m.active()
	if (len(current) > 0 && (e != nil || !bytes.Equal(check, current))) || (len(current) == 0 && !os.IsNotExist(e)) {
		return errors.New("登录文件有变化，已停止")
	}
	if writeAtomic(filepath.Join(m.workHome, "auth.json"), target) != nil {
		return errors.New("无法写入目标登录")
	}
	v, e := m.active()
	if e != nil || !bytes.Equal(v, target) {
		return errors.New("登录回读校验失败，已保留备份")
	}
	return nil
}
func (m manager) restoreLatest() error {
	dir := filepath.Join(m.dataRoot, "backups")
	files, e := os.ReadDir(dir)
	if e != nil {
		return errors.New("无法读取备份目录")
	}
	for i := len(files) - 1; i >= 0; i-- {
		f := files[i]
		if filepath.Ext(f.Name()) != ".dpapi" {
			continue
		}
		b, e := m.open(filepath.Join(dir, f.Name()))
		a, err := identify(b)
		if e != nil || err != nil {
			return errors.New("无法核对最近备份")
		}
		saved, e := m.loadProfile(a.Email, a.ID)
		p, _ := identify(saved)
		if e != nil || p.Subject != a.Subject {
			return errors.New("备份身份与已保存账号不一致")
		}
		cur, e := m.active()
		if e != nil && !os.IsNotExist(e) {
			return errors.New("无法读取当前登录")
		}
		if e == nil {
			if e = m.save(cur, false); e != nil {
				return e
			}
		}
		return m.replace(cur, b)
	}
	return errors.New("没有可用备份")
}
