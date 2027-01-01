package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestExtractHome(t *testing.T) {
	for _, tc := range []struct {
		env, want string
		valid     bool
	}{
		{"ONE=sample\x00codex_Home=示例目录=2\x00TWO=value\x00\x00", "示例目录=2", true},
		{"ALT_CODEX_HOME=sample\x00\x00", "", true},
		{"CODEX_HOME=one\x00Codex_Home=two\x00\x00", "", false},
		{"CODEX_HOME=\x00\x00", "", false},
		{"CODEX_HOME=partial\x00", "", false},
		{"OTHER=partial", "", false},
	} {
		got, ok := extractHome(utf16.Encode([]rune(tc.env)))
		if got != tc.want || ok != tc.valid {
			t.Fatalf("unexpected result for synthetic block %q", tc.env)
		}
	}
}

func TestLoginFileIdentity(t *testing.T) {
	main, other := t.TempDir(), t.TempDir()
	for _, tc := range []struct {
		dir  string
		want loginScope
	}{
		{"", shared}, {main, shared}, {main + "\\.", shared}, {other, separate},
		{"relative", uncertain}, {filepath.Join(other, "missing"), uncertain},
		{"\\\\host\\share", uncertain},
	} {
		if got := compareHomes(main, tc.dir); got != tc.want {
			t.Fatalf("directory comparison: got %v, want %v", got, tc.want)
		}
	}
	a, b := filepath.Join(main, "auth.json"), filepath.Join(other, "auth.json")
	if err := os.WriteFile(a, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if compareHomes(main, other) != separate {
		t.Fatal("independent home without login should pass")
	}
	t.Run("hardlink", func(t *testing.T) {
		if err := os.Link(a, b); os.IsPermission(err) {
			t.Skip("test environment does not allow hard links")
		} else if err != nil {
			t.Fatal(err)
		}
		if compareHomes(main, other) != shared {
			t.Fatal("linked login must block")
		}
	})
	third := t.TempDir()
	if err := os.WriteFile(filepath.Join(third, "auth.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if compareHomes(main, third) != separate {
		t.Fatal("distinct files with matching bytes")
	}
	invalid := t.TempDir()
	if err := os.Mkdir(filepath.Join(invalid, "auth.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if compareHomes(main, invalid) != uncertain {
		t.Fatal("a directory is not a login file")
	}
}

func TestIndependentInstanceSurvivesShutdown(t *testing.T) {
	const app = "Apps\\WindowsApps\\OpenAI.Codex_1\\app\\"
	const copyDir = "Apps\\portable\\"
	group := func(base string, id uint32) []instanceProcess {
		return []instanceProcess{
			{id + 2, id + 1, base + "resources\\codex.exe", 3, false},
			{id + 1, id, base + "ChatGPT.exe", 2, true},
			{id, 0, base + "ChatGPT.exe", 1, true},
		}
	}
	for _, path := range []string{copyDir, app} {
		independent := group(path, 20)
		independent = append(independent, instanceProcess{30, 0, "tools\\codex.exe", 4, false})
		scope := func(p instanceProcess) loginScope {
			if p.pid >= 20 {
				return separate
			}
			return shared
		}
		var before, after processSnapshot
		before.classify(append(group(app, 10), independent...), scope)
		after.classify(independent, scope)
		if !slices.Equal(before.desktop, []uint32{10}) || !slices.Equal(before.backend, []uint32{12}) ||
			len(before.targets) != 1 || before.targets[0].pid != 10 || len(before.isolated) != 3 ||
			before.codexExe != app+"resources\\codex.exe" || !strings.Contains(before.confirmation("test"), "保留运行") {
			t.Fatalf("unexpected plan: %+v", before)
		}
		err := quiesceWith(before, func(pids []uint32) error {
			if !slices.Equal(pids, []uint32{10}) {
				t.Fatal("wrong exit target")
			}
			return nil
		}, func() (processSnapshot, error) { return after, nil }, func() { t.Fatal("should not wait") }, 2)
		if err != nil || !after.idle() {
			t.Fatalf("independent instance blocked: %v", err)
		}
	}
}

func TestStopBeforeClosingOnConflict(t *testing.T) {
	const app = "Apps\\WindowsApps\\OpenAI.Codex_1\\app\\"
	root := instanceProcess{1, 0, app + "ChatGPT.exe", 2, true}
	for _, p := range []instanceProcess{
		{2, 0, app + "resources\\codex.exe", 3, false},
		{2, 1, app + "resources\\codex.exe", 1, false}, // stale parent PID
		{2, 1, "editor\\codex.exe", 3, false},
		{2, 0, "other\\ChatGPT.exe", 3, true},
	} {
		for _, kind := range []loginScope{uncertain, shared} {
			var s processSnapshot
			s.classify([]instanceProcess{root, p}, func(item instanceProcess) loginScope {
				if item.pid == 1 {
					return shared
				}
				return kind
			})
			err := quiesceWith(s, func([]uint32) error { t.Fatal("closed main despite conflict"); return nil }, nil, nil, 1)
			if err == nil || !strings.Contains(err.Error(), "PID 2") || s.idle() {
				t.Fatalf("conflict missed: %+v", s)
			}
		}
	}
}

func TestIndependentParentCannotExemptSharedChild(t *testing.T) {
	var s processSnapshot
	s.classify([]instanceProcess{{1, 0, "other\\ChatGPT.exe", 1, true}, {2, 1, "other\\resources\\codex.exe", 2, false}},
		func(p instanceProcess) loginScope {
			if p.pid == 1 {
				return separate
			}
			return shared
		})
	if s.preflight() == nil || len(s.conflicts) != 1 {
		t.Fatal("shared backend was ignored")
	}
}

func TestShortLivedConflict(t *testing.T) {
	for _, persistent := range []bool{true, false} {
		calls := 0
		s, err := inspectWithRetry(func() (processSnapshot, error) {
			calls++
			if calls == 1 || persistent {
				return processSnapshot{conflicts: []processIdentity{{"codex.exe", 7}}}, nil
			}
			return processSnapshot{}, nil
		}, func() {}, 3)
		if err != nil || (s.preflight() != nil) != persistent || calls < 2 {
			t.Fatal("bad retry decision")
		}
	}
}
