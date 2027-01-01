package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type dpapiProtector struct{}

func (dpapiProtector) Protect(input []byte) ([]byte, error) {
	if len(input) == 0 {
		return nil, errors.New("empty input")
	}
	in := windows.DataBlob{Size: uint32(len(input)), Data: &input[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, 0x1, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...), nil
}

func (dpapiProtector) Unprotect(input []byte) ([]byte, error) {
	if len(input) == 0 {
		return nil, errors.New("empty input")
	}
	in := windows.DataBlob{Size: uint32(len(input)), Data: &input[0]}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, 0x1, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...), nil
}

type processSnapshot struct {
	targets    []processStamp
	isolated   []uint32
	conflicts  []processIdentity
	desktop    []uint32
	backend    []uint32
	unknown    bool
	unreadable []processIdentity
	codexExe   string
}

type processIdentity struct {
	name string
	pid  uint32
}

func processPath(pid uint32) (string, int64, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", 0, err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return "", 0, err
	}
	return windows.UTF16ToString(buf[:n]), startTime(h), nil
}

func isCodexDesktop(path string) bool {
	p := strings.ToLower(filepath.Clean(path))
	return packaged(p) || strings.Contains(p, `\codex-profile-launcher\profile-runtime\`)
}

// Never guess when a matching process cannot be inspected. The tool must not
// replace credentials while another Codex process may still refresh them.
func inspectProcesses() (processSnapshot, error) {
	var out processSnapshot
	home, err := os.UserHomeDir()
	if err != nil {
		return out, err
	}
	workHome := filepath.Join(home, ".codex")
	var processes []instanceProcess
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return out, errors.New("无法检查正在运行的程序")
	}
	defer windows.CloseHandle(h)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(h, &e); err == nil; err = windows.Process32Next(h, &e) {
		name := strings.ToLower(windows.UTF16ToString(e.ExeFile[:]))
		if name != "chatgpt.exe" && name != "codex.exe" {
			continue
		}
		path, started, pathErr := processPath(e.ProcessID)
		if pathErr != nil || path == "" || started == 0 || !strings.EqualFold(filepath.Base(path), name) {
			out.incomplete(name, e.ProcessID)
			continue
		}
		desktop := name == "chatgpt.exe"
		if desktop && !bundledDesktop(path) {
			continue
		}
		processes = append(processes, instanceProcess{e.ProcessID, e.ParentProcessID, path, started, desktop})
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return out, errors.New("程序进程列表不完整")
	}
	out.classify(processes, func(p instanceProcess) loginScope {
		other, ok := processHome(p.pid, p.started)
		if !ok {
			return uncertain
		}
		return compareHomes(workHome, other)
	})
	return out, nil
}

// A process may exit between the snapshot and OpenProcess. Treat that as an
// incomplete observation, then retry: never treat it as proof of termination.
func inspectionError(snapshot processSnapshot, scanErr error) error {
	if scanErr != nil {
		return errors.New("系统未能返回完整的进程列表；请稍等后重试")
	}
	if len(snapshot.unreadable) == 0 {
		return errors.New("仍有进程无法确认；请稍等后重试")
	}
	var details []string
	for i, process := range snapshot.unreadable {
		if i == 5 {
			details = append(details, "等")
			break
		}
		details = append(details, fmt.Sprintf("%s (PID %d)", process.name, process.pid))
	}
	return fmt.Errorf("无法确认以下进程的登录目录或运行状态：%s。请退出相关程序后重试", strings.Join(details, "、"))
}

func inspectWithRetry(inspect func() (processSnapshot, error), wait func(), attempts int) (processSnapshot, error) {
	var last processSnapshot
	lastErr := errors.New("no scan")
	for i := 0; i < attempts; i++ {
		last, lastErr = inspect()
		// A short-lived CLI can finish while we inspect it. Return the last
		// complete inventory even on a persistent conflict for recovery logic.
		if lastErr == nil && !last.unknown && (len(last.conflicts) == 0 || i+1 == attempts) {
			return last, nil
		}
		if i+1 < attempts {
			wait()
		}
	}
	return last, inspectionError(last, lastErr)
}

func inspectWithShortRetry() (processSnapshot, error) {
	return inspectWithRetry(inspectProcesses, func() { time.Sleep(250 * time.Millisecond) }, 8)
}

var (
	user32             = windows.NewLazySystemDLL("user32.dll")
	sendMessageTimeout = user32.NewProc("SendMessageTimeoutW")
	messageBoxProc     = user32.NewProc("MessageBoxW")
)

func messageBox(title, body string, flags uintptr) int {
	t, _ := windows.UTF16PtrFromString(title)
	b, _ := windows.UTF16PtrFromString(body)
	r, _, _ := messageBoxProc.Call(0, uintptr(unsafe.Pointer(b)), uintptr(unsafe.Pointer(t)), flags)
	return int(r)
}

func inform(body string)       { messageBox("Codex 账号切换器", body, 0x40) }
func warn(body string)         { messageBox("Codex 账号切换器", body, 0x30) }
func confirm(body string) bool { return messageBox("Codex 账号切换器", body, 0x24) == 6 }

// Deliver only the normal end-session signal to known Codex desktop windows.
// No forced termination or process-tree kill is performed.
func requestDesktopExit(targets []processStamp) error {
	// Keep handles open through window enumeration so a recycled PID
	// cannot receive a close request intended for an earlier process.
	set := make(map[uint32]bool, len(targets))
	for _, target := range targets {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, target.pid)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(h)
		if startTime(h) != target.started {
			return errors.New("桌面进程已更换")
		}
		set[target.pid] = true
	}
	if len(set) == 0 {
		return nil
	}
	callback := windows.NewCallback(func(hwnd windows.HWND, _ uintptr) uintptr {
		var pid uint32
		if _, err := windows.GetWindowThreadProcessId(hwnd, &pid); err == nil && set[pid] {
			var ignored uintptr
			sendMessageTimeout.Call(uintptr(hwnd), 0x0016, 1, 1, 0x2, 2000, uintptr(unsafe.Pointer(&ignored)))
		}
		return 1
	})
	return windows.EnumWindows(callback, nil)
}

// Ask the desktop to finish, then refuse to touch login files if a shared or
// unidentified process remains. Running CLI/IDE sessions are never forcefully terminated.
func quiesceWith(before processSnapshot, request func([]uint32) error, inspect func() (processSnapshot, error), wait func(), attempts int) error {
	if err := before.preflight(); err != nil {
		return err
	}
	if err := request(before.desktop); err != nil {
		return errors.New("无法请求 Codex 桌面程序退出")
	}
	var now processSnapshot
	lastErr := errors.New("no scan")
	for i := 0; i < attempts; i++ {
		now, lastErr = inspect()
		if lastErr == nil && now.idle() {
			return nil
		}
		if i+1 < attempts {
			wait()
		}
	}
	if lastErr != nil || now.unknown {
		return inspectionError(now, lastErr)
	}
	if len(now.conflicts) > 0 && len(now.backend) == 0 && len(now.desktop) == 0 {
		return fmt.Errorf("仍有其他实例可能使用主登录目录（PID %d），请退出后重试", now.conflicts[0].pid)
	}
	var details []string
	for _, pid := range now.desktop {
		if len(details) == 5 {
			break
		}
		details = append(details, fmt.Sprintf("桌面版 PID %d", pid))
	}
	for _, pid := range now.backend {
		if len(details) == 5 {
			break
		}
		details = append(details, fmt.Sprintf("codex.exe PID %d", pid))
	}
	return fmt.Errorf("仍有 Codex 进程在运行（%s）；请退出桌面版和终端/编辑器中的 Codex 后重试", strings.Join(details, "、"))
}

func quiesce(before processSnapshot) error {
	return quiesceWith(before, func([]uint32) error { return requestDesktopExit(before.targets) }, inspectProcesses, func() { time.Sleep(250 * time.Millisecond) }, 80)
}

func startDesktop() error {
	// Shell activation preserves the Microsoft Store package identity.
	return exec.Command("explorer.exe", `shell:AppsFolder\OpenAI.Codex_2p2nqsd0c76g0!App`).Start()
}

var authStoreLine = regexp.MustCompile(`^\s*(?:cli_auth_credentials_store|["']cli_auth_credentials_store["'])\s*=\s*["']([^"']+)["']\s*(?:#.*)?$`)

func configuredFileAuth(config []byte) bool {
	// Only a root-level option may select the CLI auth store. Fail closed on
	// duplicate or explicitly non-file values rather than reading a keyring.
	count := 0
	for _, line := range strings.Split(strings.TrimPrefix(string(config), "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			break
		}
		if strings.HasPrefix(line, "#") || !strings.Contains(line, "cli_auth_credentials_store") {
			continue
		}
		match := authStoreLine.FindStringSubmatch(line)
		if len(match) != 2 || match[1] != "file" {
			return false
		}
		count++
	}
	return count <= 1
}

func mentionsNonFileStore(value any) bool {
	switch x := value.(type) {
	case map[string]any:
		for key, value := range x {
			if strings.EqualFold(strings.ReplaceAll(key, "_", ""), "cliauthcredentialsstore") && value != nil {
				switch v := value.(type) {
				case string:
					if v != "file" {
						return true
					}
				case map[string]any:
					if mode, ok := v["value"].(string); !ok || mode != "file" {
						return true
					}
				default:
					return true
				}
			}
			if mentionsNonFileStore(value) {
				return true
			}
		}
	case []any:
		for _, value := range x {
			if mentionsNonFileStore(value) {
				return true
			}
		}
	}
	return false
}

func findCodexExe() (string, error) {
	if path, err := exec.LookPath("codex.exe"); err == nil {
		return path, nil
	}
	// Query the current user's installed package if the desktop is already
	// closed and Explorer's PATH does not contain the bundled backend.
	script := `(Get-AppxPackage -Name OpenAI.Codex | Select-Object -First 1 -ExpandProperty InstallLocation)`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return "", errors.New("package not found")
	}
	path := filepath.Join(root, "app", "resources", "codex.exe")
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return "", errors.New("backend not found")
	}
	return path, nil
}

func validateAuthMode(workHome, exe string) error {
	config, err := os.ReadFile(filepath.Join(workHome, "config.toml"))
	if err != nil || !configuredFileAuth(config) {
		return errors.New("桌面端未使用受支持的文件凭据存储，已停止")
	}
	if exe == "" {
		exe, err = findCodexExe()
		if err != nil {
			return errors.New("找不到 Codex 后端，无法检查受管设置")
		}
	}
	cmd := exec.Command(exe, "app-server", "--print-startup-config")
	for _, item := range os.Environ() {
		if !strings.EqualFold(strings.SplitN(item, "=", 2)[0], "CODEX_HOME") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	cmd.Env = append(cmd.Env, "CODEX_HOME="+workHome)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return errors.New("无法检查 Codex 的受管登录设置")
	}
	var payload map[string]any
	if json.Unmarshal(out, &payload) != nil || mentionsNonFileStore(payload["configRequirements"]) {
		return errors.New("受管登录设置不支持文件切换，已停止")
	}
	return nil
}

func checkSandboxOrigin() error {
	for _, key := range []string{"CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED"} {
		if os.Getenv(key) != "" {
			return fmt.Errorf("请从资源管理器打开切换器，不要从 Codex 沙盒内启动")
		}
	}
	return nil
}
