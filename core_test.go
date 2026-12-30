package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeProtector struct{}

func (fakeProtector) Protect(in []byte) ([]byte, error) {
	out := []byte("FAKE-ENCRYPTED:")
	for i := len(in) - 1; i >= 0; i-- {
		out = append(out, in[i])
	}
	return out, nil
}
func (fakeProtector) Unprotect(in []byte) ([]byte, error) {
	if !bytes.HasPrefix(in, []byte("FAKE-ENCRYPTED:")) {
		return nil, os.ErrInvalid
	}
	in = in[len("FAKE-ENCRYPTED:"):]
	out := make([]byte, 0, len(in))
	for i := len(in) - 1; i >= 0; i-- {
		out = append(out, in[i])
	}
	return out, nil
}

func fakeAuth(id, refresh string) []byte {
	claims, _ := json.Marshal(map[string]any{"email": id + "@example.org", "sub": id, "email_verified": true, "exp": 2000000000, "https://api.openai.com/auth": map[string]string{"chatgpt_account_id": id}})
	token := "test." + base64.RawURLEncoding.EncodeToString(claims) + ".test"
	d := map[string]any{"last_refresh": "2026-12-01T00:00:00Z", "auth_mode": "chatgpt", "tokens": map[string]any{"account_id": id, "access_token": token, "id_token": token, "refresh_token": refresh}}
	b, _ := json.Marshal(d)
	return b
}

func fixture(t *testing.T) (manager, []byte, []byte) {
	t.Helper()
	root := t.TempDir()
	m := manager{workHome: filepath.Join(root, "work"), personalHome: filepath.Join(root, "personal"), dataRoot: filepath.Join(root, "tool-data"), crypto: fakeProtector{}}
	for _, p := range []string{m.workHome, m.personalHome} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	work, personal := fakeAuth("synthetic-work", "initial-work-refresh"), fakeAuth("synthetic-personal", "initial-personal-refresh")
	for path, data := range map[string][]byte{filepath.Join(m.workHome, "auth.json"): work, filepath.Join(m.personalHome, "auth.json"): personal, filepath.Join(m.workHome, "AGENTS.md"): []byte("original global memory"), filepath.Join(m.workHome, "config.toml"): []byte("original config")} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return m, work, personal
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestInitializeAndRoundTripPreserveBothHistoriesAndRefresh(t *testing.T) {
	m, work, personal := fixture(t)
	if err := m.initialize(); err != nil {
		t.Fatal(err)
	}
	if !m.profilesReady() {
		t.Fatal("profiles not initialized")
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), work) || !bytes.Equal(mustRead(t, filepath.Join(m.personalHome, "auth.json")), personal) {
		t.Fatal("initialization changed a source")
	}
	if bytes.Contains(mustRead(t, m.profilePath("synthetic-work@example.org", "synthetic-work")), []byte("initial-work-refresh")) {
		t.Fatal("test snapshot exposes plaintext")
	}
	refreshed := fakeAuth("synthetic-work", "new-work-refresh")
	if err := os.WriteFile(filepath.Join(m.workHome, "auth.json"), refreshed, 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := m.switchTo("synthetic-personal@example.org", "synthetic-personal")
	if err != nil || !changed {
		t.Fatalf("switch to Personal: %v", err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), personal) {
		t.Fatal("wrong Personal login")
	}
	changed, err = m.switchTo("synthetic-work@example.org", "synthetic-work")
	if err != nil || !changed {
		t.Fatalf("switch to Work: %v", err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), refreshed) {
		t.Fatal("refreshed login was lost")
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.personalHome, "auth.json")), personal) {
		t.Fatal("Personal source was changed")
	}
	if string(mustRead(t, filepath.Join(m.workHome, "AGENTS.md"))) != "original global memory" || string(mustRead(t, filepath.Join(m.workHome, "config.toml"))) != "original config" {
		t.Fatal("configuration or memory was changed")
	}
}

func TestDuplicateOrUnknownAccountsNeverOverwrite(t *testing.T) {
	m, work, _ := fixture(t)
	if err := os.WriteFile(filepath.Join(m.personalHome, "auth.json"), work, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.initialize(); err == nil {
		t.Fatal("same account accepted")
	}
	if m.profilesReady() {
		t.Fatal("partial profiles created")
	}
	m, _, _ = fixture(t)
	if err := m.initialize(); err != nil {
		t.Fatal(err)
	}
	unknown := fakeAuth("synthetic-third-account", "third-refresh")
	if err := os.WriteFile(filepath.Join(m.workHome, "auth.json"), unknown, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.switchTo("synthetic-personal@example.org", "synthetic-personal"); err == nil {
		t.Fatal("unknown account accepted")
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), unknown) {
		t.Fatal("unknown account overwritten")
	}
}

func TestCorruptProfileDoesNotChangeActiveLogin(t *testing.T) {
	m, work, _ := fixture(t)
	if err := m.initialize(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.profilePath("synthetic-personal@example.org", "synthetic-personal"), []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.switchTo("synthetic-personal@example.org", "synthetic-personal"); err == nil {
		t.Fatal("corrupt profile accepted")
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), work) {
		t.Fatal("active login changed")
	}
}

func TestRestorePreviousLoginPreservesEncryptedRecovery(t *testing.T) {
	m, work, _ := fixture(t)
	if err := m.initialize(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.switchTo("synthetic-personal@example.org", "synthetic-personal"); err != nil {
		t.Fatal(err)
	}
	if err := m.restoreLatest(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), work) {
		t.Fatal("original login not restored")
	}
	entries, err := os.ReadDir(filepath.Join(m.dataRoot, "backups"))
	if err != nil || len(entries) < 2 {
		t.Fatal("recovery copies not preserved")
	}
}

func TestSaveCurrentRejectsWrongAccount(t *testing.T) {
	m, _, _ := fixture(t)
	if err := m.initialize(); err != nil {
		t.Fatal(err)
	}
	before := mustRead(t, m.profilePath("synthetic-personal@example.org", "synthetic-personal"))
	if err := m.saveCurrent("synthetic-personal@example.org"); err == nil {
		t.Fatal("wrong account accepted")
	}
	if !bytes.Equal(before, mustRead(t, m.profilePath("synthetic-personal@example.org", "synthetic-personal"))) {
		t.Fatal("saved profile changed")
	}
}

func TestDPAPIProtectsSyntheticData(t *testing.T) {
	p := dpapiProtector{}
	plain := fakeAuth("synthetic-dpapi", "synthetic-secret-not-real")
	cipher, err := p.Protect(plain)
	if err != nil {
		t.Fatalf("DPAPI protection: %v", err)
	}
	if bytes.Contains(cipher, []byte("synthetic-secret-not-real")) {
		t.Fatal("plaintext in ciphertext")
	}
	out, err := p.Unprotect(cipher)
	if err != nil || !bytes.Equal(out, plain) {
		t.Fatalf("DPAPI round trip: %v", err)
	}
}

func TestDPAPIEndToEndWithSyntheticAccounts(t *testing.T) {
	m, work, personal := fixture(t)
	m.crypto = dpapiProtector{}
	if err := m.initialize(); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(mustRead(t, m.profilePath("synthetic-work@example.org", "synthetic-work")), []byte("initial-work-refresh")) {
		t.Fatal("plaintext appeared in protected profile")
	}
	if _, err := m.switchTo("synthetic-personal@example.org", "synthetic-personal"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), personal) {
		t.Fatal("wrong synthetic target")
	}
	if err := m.restoreLatest(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), work) {
		t.Fatal("synthetic login not restored")
	}
}

func TestUnicodeDirectories(t *testing.T) {
	root := filepath.Join(t.TempDir(), "模拟账号切换器")
	m := manager{workHome: filepath.Join(root, "工作"), personalHome: filepath.Join(root, "个人"), dataRoot: filepath.Join(root, "数据"), crypto: dpapiProtector{}}
	for _, p := range []string{m.workHome, m.personalHome} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	work, personal := fakeAuth("synthetic-work", "w"), fakeAuth("synthetic-personal", "p")
	if err := os.WriteFile(filepath.Join(m.workHome, "auth.json"), work, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.personalHome, "auth.json"), personal, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.initialize(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.switchTo("synthetic-personal@example.org", "synthetic-personal"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(m.workHome, "auth.json")), personal) {
		t.Fatal("wrong target in Unicode directory")
	}
}

func TestFileAuthModeFailsClosed(t *testing.T) {
	tests := []struct {
		text string
		want bool
	}{
		{"model = \"x\"\n[desktop]\nfoo = true\n", true},
		{"cli_auth_credentials_store = \"file\"\n", true},
		{"cli_auth_credentials_store = 'keyring'\n", false},
		{"cli_auth_credentials_store = \"auto\"\n", false},
		{"cli_auth_credentials_store = true\n", false},
		{"cli_auth_credentials_store = \"file\"\ncli_auth_credentials_store = \"file\"\n", false},
		{"# cli_auth_credentials_store = 'keyring'\n", true},
	}
	for _, tt := range tests {
		if got := configuredFileAuth([]byte(tt.text)); got != tt.want {
			t.Errorf("configuredFileAuth(%q)=%v", tt.text, got)
		}
	}
}

func TestDesktopClassification(t *testing.T) {
	if !isCodexDesktop(`Apps\WindowsApps\OpenAI.Codex_1_x64__abc\app\ChatGPT.exe`) {
		t.Fatal("packaged desktop not recognized")
	}
	if !isCodexDesktop(`Apps\Codex-Profile-Launcher\profile-runtime\v\ChatGPT.exe`) {
		t.Fatal("Personal runtime not recognized")
	}
	if isCodexDesktop(`Apps\WindowsApps\OpenAI.ChatGPT-Desktop_abc\ChatGPT.exe`) {
		t.Fatal("Classic app wrongly classified")
	}
}

func TestShutdownStopsIfAnyBackendOrUnknownProcessRemains(t *testing.T) {
	called := false
	request := func(ids []uint32) error { called = true; return nil }
	noWait := func() {}
	if err := quiesceWith(processSnapshot{unknown: true}, request, func() (processSnapshot, error) { return processSnapshot{}, nil }, noWait, 1); err == nil || called {
		t.Fatal("unknown process should stop before requesting exit")
	}
	called = false
	if err := quiesceWith(processSnapshot{desktop: []uint32{10}}, request, func() (processSnapshot, error) { return processSnapshot{backend: []uint32{20}}, nil }, noWait, 2); err == nil || !called {
		t.Fatal("remaining backend should block the switch")
	}
	if err := quiesceWith(processSnapshot{desktop: []uint32{10}}, request, func() (processSnapshot, error) { return processSnapshot{}, nil }, noWait, 1); err != nil {
		t.Fatalf("closed desktop should pass: %v", err)
	}
}

func TestShutdownRetriesIncompleteScansUntilProcessesExit(t *testing.T) {
	checks, waits, requests := 0, 0, 0
	request := func(ids []uint32) error {
		requests++
		if len(ids) != 1 || ids[0] != 10 {
			t.Fatalf("unexpected exit targets: %v", ids)
		}
		return nil
	}
	inspect := func() (processSnapshot, error) {
		checks++
		switch checks {
		case 1:
			return processSnapshot{unknown: true}, nil
		case 2:
			return processSnapshot{}, errors.New("transient snapshot failure")
		case 3:
			return processSnapshot{backend: []uint32{20}}, nil
		default:
			return processSnapshot{}, nil
		}
	}
	if err := quiesceWith(processSnapshot{desktop: []uint32{10}}, request, inspect, func() { waits++ }, 4); err != nil {
		t.Fatalf("transient failures and exiting process should be retried: %v", err)
	}
	if checks != 4 || waits != 3 || requests != 1 {
		t.Fatalf("checks=%d waits=%d requests=%d", checks, waits, requests)
	}
}

func TestShutdownDoesNotProceedWhenChecksRemainIncomplete(t *testing.T) {
	checks, waits := 0, 0
	inspect := func() (processSnapshot, error) {
		checks++
		return processSnapshot{unknown: true, unreadable: []processIdentity{{name: "codex.exe", pid: 42}}}, nil
	}
	err := quiesceWith(processSnapshot{}, func([]uint32) error { return nil }, inspect, func() { waits++ }, 3)
	if err == nil || !strings.Contains(err.Error(), "codex.exe (PID 42)") || checks != 3 || waits != 2 {
		t.Fatalf("incomplete state must block with an actionable hint: err=%v checks=%d waits=%d", err, checks, waits)
	}
}

func TestPreflightRetriesIncompleteScansButNeverAcceptsThem(t *testing.T) {
	checks, waits := 0, 0
	inspect := func() (processSnapshot, error) {
		checks++
		if checks == 1 {
			return processSnapshot{unknown: true}, nil
		}
		return processSnapshot{desktop: []uint32{10}}, nil
	}
	snapshot, err := inspectWithRetry(inspect, func() { waits++ }, 2)
	if err != nil || checks != 2 || waits != 1 || len(snapshot.desktop) != 1 {
		t.Fatalf("transient preflight should recover: err=%v checks=%d waits=%d", err, checks, waits)
	}
	checks = 0
	_, err = inspectWithRetry(func() (processSnapshot, error) { checks++; return processSnapshot{unknown: true}, nil }, func() {}, 2)
	if err == nil || checks != 2 {
		t.Fatalf("incomplete preflight accepted: err=%v checks=%d", err, checks)
	}
}

func TestShutdownReportsPersistentBackend(t *testing.T) {
	err := quiesceWith(processSnapshot{}, func([]uint32) error { return nil }, func() (processSnapshot, error) {
		return processSnapshot{backend: []uint32{123}}, nil
	}, func() {}, 2)
	if err == nil || !strings.Contains(err.Error(), "codex.exe PID 123") {
		t.Fatalf("remaining backend must block and be identifiable: %v", err)
	}
}

// Opt-in diagnostic: read process metadata and non-secret auth-store settings
// only. It never opens auth.json, signals windows, or starts an account switch.
func TestLiveReadOnlyPreflight(t *testing.T) {
	if os.Getenv("CODEX_SWITCHER_LIVE_READONLY") != "1" {
		t.Skip("requires explicit read-only opt-in")
	}
	snapshot, err := inspectProcesses()
	if err != nil || snapshot.unknown {
		t.Fatalf("process inventory unavailable: %v", err)
	}
	if len(snapshot.desktop) == 0 {
		t.Fatal("expected the running Codex desktop to be visible")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := validateAuthMode(filepath.Join(home, ".codex"), snapshot.codexExe); err != nil {
		t.Fatal(err)
	}
	t.Logf("desktop processes detected: %d; backend processes detected: %d; file-based auth preflight passed", len(snapshot.desktop), len(snapshot.backend))
}
func (m manager) initialize() error {
	x, _ := m.active()
	y, _ := readRegular(filepath.Join(m.personalHome, "auth.json"))
	a, _ := identify(x)
	b, _ := identify(y)
	if a.Email == b.Email {
		return os.ErrInvalid
	}
	if e := m.save(x, true); e != nil {
		return e
	}
	return m.save(y, true)
}
func (m manager) profilesReady() bool { a, _ := m.list(); return len(a) == 2 }
func (m manager) saveCurrent(email string) error {
	b, _ := m.active()
	a, _ := identify(b)
	if a.Email != email {
		return os.ErrInvalid
	}
	return m.syncCurrent(false)
}
