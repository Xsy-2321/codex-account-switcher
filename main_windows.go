package main

import (
	_ "embed"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"fyne.io/systray"
	"golang.org/x/sys/windows"
)

//go:embed icon.ico
var icon []byte

var busy atomic.Bool

// Set the process default before creating any message boxes or tray windows.
// The native menu is then drawn at the monitor DPI instead of stretching a 96 DPI bitmap.
func enableHighDPI() {
	setContext := user32.NewProc("SetProcessDpiAwarenessContext")
	if setContext.Find() == nil {
		const perMonitorV2 = ^uintptr(3) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 (-4)
		if ok, _, _ := setContext.Call(perMonitorV2); ok != 0 {
			return
		}
	}
	// Older Windows versions support system DPI awareness.
	if legacy := user32.NewProc("SetProcessDPIAware"); legacy.Find() == nil {
		legacy.Call()
	}
}

func main() {
	enableHighDPI()
	if err := checkSandboxOrigin(); err != nil {
		warn(err.Error())
		return
	}
	name, _ := windows.UTF16PtrFromString(`Local\CodexAccountSwitcherOneInstance`)
	mutex, err := windows.CreateMutex(nil, true, name)
	if mutex != 0 {
		defer windows.CloseHandle(mutex)
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		inform("切换器已经运行，请查看任务栏右下角托盘。")
		return
	}
	if err != nil {
		warn("无法确认切换器是否已运行，已停止。")
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		warn("无法找到当前 Windows 用户目录。")
		return
	}
	exe, err := os.Executable()
	if err != nil {
		warn("无法找到切换器所在文件夹。")
		return
	}
	m := manager{
		workHome: filepath.Join(home, ".codex"),

		dataRoot: filepath.Join(filepath.Dir(exe), "data"),
		crypto:   dpapiProtector{},
	}
	if err := m.migrate(); err != nil {
		warn(err.Error())
		return
	}
	// A login made in an empty CODEX_HOME (codex login) can be added this way
	// without signing the desktop out, which would revoke its session.
	if len(os.Args) == 3 && os.Args[1] == "-import" {
		importLogin(m, os.Args[2])
		return
	}
	systray.Run(func() { ready(m) }, func() {})
}

func importLogin(m manager, path string) {
	data, err := readRegular(path)
	if err != nil {
		warn("无法读取要导入的登录文件。")
		return
	}
	a, err := identify(data)
	if err != nil {
		warn("未识别完整登录：" + err.Error())
		return
	}
	if !confirm("将这份登录加密保存为以下账号？\n\n" + a.title()) {
		return
	}
	if err = m.save(data, true); err != nil {
		warn(err.Error())
		return
	}
	inform("已保存 " + a.title() + "。")
}

func operate(m manager, label string, action func() (string, error), refresh func()) {
	if !busy.CompareAndSwap(false, true) {
		warn("已有操作正在进行，请稍候。")
		return
	}
	defer busy.Store(false)
	before, err := inspectWithShortRetry()
	if err != nil {
		warn("无法完整检查 Codex 进程，已停止操作。\n\n" + err.Error())
		return
	}
	if err := before.preflight(); err != nil {
		warn(err.Error())
		return
	}
	if err := validateAuthMode(m.workHome, before.codexExe); err != nil {
		warn(err.Error())
		return
	}
	if !confirm(before.confirmation(label)) {
		return
	}
	// The confirmation dialog can stay open indefinitely.
	fresh, err := inspectWithShortRetry()
	if err != nil {
		warn(err.Error())
		return
	}
	if err := fresh.preflight(); err != nil {
		warn(err.Error())
		return
	}
	if !slices.Equal(before.targets, fresh.targets) {
		warn("主桌面端在确认期间发生变化，未关闭任何窗口，请重新选择账号。")
		return
	}
	before = fresh
	wasOpen := len(before.desktop) > 0
	if err := quiesce(before); err != nil {
		warn(err.Error() + "\n\n没有更改登录数据。")
		if wasOpen {
			if current, e := inspectWithShortRetry(); e == nil && len(current.desktop) == 0 {
				_ = startDesktop()
			}
		}
		return
	}
	// Recheck immediately before touching credentials; do not continue when
	// another process was started during shutdown.
	current, err := inspectWithShortRetry()
	if err != nil || !current.idle() {
		message := "Codex 又被打开或进程状态无法确认；没有更改登录数据。"
		if err != nil {
			message += "\n\n" + err.Error()
		}
		warn(message)
		if wasOpen && err == nil && len(current.desktop) == 0 {
			_ = startDesktop()
		}
		return
	}
	message, err := action()
	refresh()
	if err != nil {
		warn("操作未完成：" + err.Error() + "\n\n原有配置与记忆没有改动。")
		if wasOpen {
			_ = startDesktop()
		}
		return
	}
	if err := startDesktop(); err != nil {
		inform(message + "\n\n无法自动打开 Codex，请从开始菜单手动启动。")
		return
	}
	inform(message + "\n\n已请求重新打开 Codex。")
}
