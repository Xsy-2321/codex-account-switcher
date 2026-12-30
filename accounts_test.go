package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFourAccounts(t *testing.T) {
	m, work, _ := fixture(t)
	if e := m.initialize(); e != nil {
		t.Fatal(e)
	}
	for _, id := range []string{"third", "fourth"} {
		if e := m.save(fakeAuth(id, "mock"), true); e != nil {
			t.Fatal(e)
		}
	}
	all, e := m.list()
	if e != nil || len(all) != 4 {
		t.Fatal("bad list", e)
	}
	for _, id := range []string{"third", "fourth", "synthetic-personal", "synthetic-work"} {
		email := id + "@example.org"
		if _, e = m.switchTo(email, id); e != nil {
			t.Fatal(e)
		}
		b, _ := m.active()
		a, e := identify(b)
		if e != nil || a.Email != email {
			t.Fatal("incorrect destination")
		}
	}
	path := m.profilePath("SYNTHETIC-WORK@example.org", "synthetic-work")
	initial := mustRead(t, path)
	if e = m.syncCurrent(false); e != nil || !bytes.Equal(initial, mustRead(t, path)) {
		t.Fatal("unnecessary write")
	}
	if e = m.save(bytes.ReplaceAll(work, []byte("2026-12"), []byte("2026-11")), true); e == nil {
		t.Fatal("older version accepted")
	}
	if e = m.save(bytes.ReplaceAll(work, []byte(`"account_id":"synthetic-work"`), []byte(`"account_id":"other"`)), true); e == nil {
		t.Fatal("mismatch accepted")
	}
	if !bytes.Equal(initial, mustRead(t, path)) {
		t.Fatal("snapshot damaged")
	}
	if e = os.Remove(filepath.Join(m.workHome, "auth.json")); e != nil {
		t.Fatal(e)
	}
	if e = m.syncCurrent(false); e == nil || !bytes.Equal(initial, mustRead(t, path)) {
		t.Fatal("logout damaged snapshot")
	}
	if e = m.restoreLatest(); e != nil {
		t.Fatal(e)
	}
}
func TestFileNotification(t *testing.T) {
	m, _, _ := fixture(t)
	if e := m.initialize(); e != nil {
		t.Fatal(e)
	}
	ch := make(chan bool, 16)
	go watch(m.workHome, ch)
	select {
	case ok := <-ch:
		if !ok {
			t.Fatal("listener unavailable")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("listener timeout")
	}
	time.Sleep(80 * time.Millisecond)
	if e := writeAtomic(filepath.Join(m.workHome, "other.json"), []byte("dummy")); e != nil {
		t.Fatal(e)
	}
	select {
	case <-ch:
		t.Fatal("unrelated event")
	case <-time.After(120 * time.Millisecond):
	}
	b := fakeAuth("synthetic-work", "updated")
	if e := writeAtomic(filepath.Join(m.workHome, "auth.json"), b); e != nil {
		t.Fatal(e)
	}
	select {
	case ok := <-ch:
		if !ok {
			t.Fatal("listener failed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing event")
	}
	if e := m.syncCurrent(false); e != nil {
		t.Fatal(e)
	}
	got, e := m.loadProfile("synthetic-work@example.org", "synthetic-work")
	if e != nil || !bytes.Equal(b, got) {
		t.Fatal("sync failed")
	}
}

func token(claims map[string]any) string {
	b, _ := json.Marshal(claims)
	return "test." + base64.RawURLEncoding.EncodeToString(b) + ".test"
}

// fakeLogin mirrors a real login: the ID token can name a different workspace
// (idAccount) than the access token, while both carry the same user.
func fakeLogin(email, user, idAccount, account, plan, refresh string) []byte {
	id := token(map[string]any{"email": email, "sub": user, "email_verified": true, "https://api.openai.com/auth": map[string]string{"chatgpt_account_id": idAccount, "chatgpt_user_id": user, "chatgpt_plan_type": plan}})
	access := token(map[string]any{"exp": 2000000000, "https://api.openai.com/auth": map[string]string{"chatgpt_account_id": account, "chatgpt_user_id": user, "chatgpt_plan_type": plan}})
	b, _ := json.Marshal(map[string]any{"last_refresh": "2026-12-01T00:00:00Z", "auth_mode": "chatgpt", "tokens": map[string]any{"account_id": account, "access_token": access, "id_token": id, "refresh_token": refresh}})
	return b
}

func TestSameEmailPersonalAndWorkspace(t *testing.T) {
	m, _, _ := fixture(t)
	team := fakeLogin("shared@example.org", "user-1", "ws-team", "ws-team", "team", "team-refresh")
	personal := fakeLogin("Shared@example.org", "user-1", "ws-team", "ws-personal", "plus", "personal-refresh")
	if err := os.WriteFile(filepath.Join(m.workHome, "auth.json"), team, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.syncCurrent(false); err == nil {
		t.Fatal("unregistered account saved automatically")
	}
	for _, b := range [][]byte{team, personal} {
		if err := m.save(b, true); err != nil {
			t.Fatal(err)
		}
	}
	all, err := m.list()
	if err != nil || len(all) != 2 || all[0].title() != "shared@example.org · 个人 Plus" || all[1].title() != "shared@example.org · 工作空间 Team" {
		t.Fatal("bad list", all, err)
	}
	if _, err = m.switchTo("shared@example.org", "ws-personal"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), personal) {
		t.Fatal("wrong personal login")
	}
	if _, err = m.switchTo("shared@example.org", "ws-team"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), team) {
		t.Fatal("wrong workspace login")
	}
	if err = m.save(fakeLogin("shared@example.org", "user-2", "ws-team", "ws-team", "team", "x"), true); err == nil {
		t.Fatal("other user accepted for a saved account")
	}
	if _, err = identify(bytes.Replace(personal, []byte(`"account_id":"ws-personal"`), []byte(`"account_id":"ws-team"`), 1)); err == nil {
		t.Fatal("workspace mismatch accepted")
	}
}

func TestLegacyCopiesMigrate(t *testing.T) {
	m, work, _ := fixture(t)
	old := m.legacyPath("synthetic-work@example.org")
	cipher, _ := m.crypto.Protect(work)
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, cipher, 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := m.migrate(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("legacy copy left behind")
	}
	if !bytes.Equal(mustRead(t, m.profilePath("synthetic-work@example.org", "synthetic-work")), cipher) {
		t.Fatal("copy changed during migration")
	}
	if all, err := m.list(); err != nil || len(all) != 1 {
		t.Fatal("migrated copy not listed", err)
	}
	if err := os.WriteFile(old, cipher, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.migrate(); err == nil || !bytes.Equal(mustRead(t, old), cipher) {
		t.Fatal("conflicting migration not stopped")
	}
}
