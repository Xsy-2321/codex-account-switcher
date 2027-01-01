package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/windows"
)

type instanceProcess struct {
	pid, parent uint32
	path        string
	started     int64
	desktop     bool
}

type processStamp struct {
	pid     uint32
	started int64
}

func startTime(h windows.Handle) int64 {
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return 0
	}
	return created.Nanoseconds()
}

func packaged(path string) bool {
	return strings.Contains(strings.ToLower(filepath.Clean(path)), "\\windowsapps\\openai.codex_")
}

func bundledDesktop(path string) bool {
	if isCodexDesktop(path) {
		return true
	}
	// Recognize unpacked desktop copies without depending on a launcher name.
	info, err := os.Stat(filepath.Join(filepath.Dir(path), "resources", "codex.exe"))
	return err == nil && info.Mode().IsRegular()
}

func (s *processSnapshot) incomplete(name string, pid uint32) {
	s.unknown = true
	s.unreadable = append(s.unreadable, processIdentity{name: name, pid: pid})
}

// Group Electron helpers with their own desktop only. A CLI started inside a
// terminal is not a desktop backend just because an ancestor is the desktop.
func desktopRoot(p instanceProcess, byPID map[uint32]instanceProcess) instanceProcess {
	for i := 0; i < len(byPID); i++ {
		parent, ok := byPID[p.parent]
		if !ok || !parent.desktop || parent.started > p.started || !strings.EqualFold(parent.path, p.path) {
			return p
		}
		p = parent
	}
	return instanceProcess{}
}

func (s *processSnapshot) classify(processes []instanceProcess, scope func(instanceProcess) loginScope) {
	byPID := make(map[uint32]instanceProcess)
	roots := make(map[uint32]loginScope)
	for _, p := range processes {
		byPID[p.pid] = p
	}
	for _, p := range processes {
		if !p.desktop {
			continue
		}
		root := desktopRoot(p, byPID)
		if root.pid == 0 {
			s.incomplete("ChatGPT.exe", p.pid)
			continue
		}
		if _, ok := roots[root.pid]; ok {
			continue
		}
		kind := scope(root)
		roots[root.pid] = kind
		switch {
		case kind == uncertain:
			s.incomplete("ChatGPT.exe", root.pid)
		case kind == separate:
			s.isolated = append(s.isolated, root.pid)
		case packaged(root.path):
			s.desktop = append(s.desktop, root.pid)
			s.targets = append(s.targets, processStamp{root.pid, root.started})
		default:
			// Never close a custom runtime that could share the main login.
			s.conflicts = append(s.conflicts, processIdentity{"ChatGPT.exe", root.pid})
		}
	}
	for _, p := range processes {
		if p.desktop {
			continue
		}
		switch scope(p) {
		case uncertain:
			s.incomplete("codex.exe", p.pid)
		case separate:
			s.isolated = append(s.isolated, p.pid)
		case shared:
			s.backend = append(s.backend, p.pid)
			parent, ok := byPID[p.parent]
			if ok && parent.desktop && parent.started <= p.started && packaged(parent.path) &&
				roots[desktopRoot(parent, byPID).pid] == shared &&
				strings.EqualFold(filepath.Join(filepath.Dir(parent.path), "resources", "codex.exe"), p.path) {
				s.codexExe = p.path
			} else {
				s.conflicts = append(s.conflicts, processIdentity{"codex.exe", p.pid})
			}
		}
	}
	slices.SortFunc(s.targets, func(a, b processStamp) int { return int(a.pid) - int(b.pid) })
}

func (s processSnapshot) preflight() error {
	if s.unknown {
		return inspectionError(s, nil)
	}
	if len(s.conflicts) == 0 {
		return nil
	}
	details := []string{}
	for i, p := range s.conflicts {
		if i == 5 {
			details = append(details, "等")
			break
		}
		details = append(details, fmt.Sprintf("%s (PID %d)", p.name, p.pid))
	}
	return fmt.Errorf("以下进程使用主登录目录，或未指定独立目录：\n%s\n\n请先退出对应的终端任务、编辑器插件或其他实例，再重试。切换器没有关闭主程序。", strings.Join(details, "、"))
}

func (s processSnapshot) idle() bool {
	return !s.unknown && len(s.desktop) == 0 && len(s.backend) == 0 && len(s.conflicts) == 0
}

func (s processSnapshot) confirmation(label string) string {
	action := "将请求打开主桌面端。"
	if len(s.desktop) > 0 {
		action = "将关闭并重新打开主桌面端，未完成的任务可能中断。"
	}
	if len(s.isolated) > 0 {
		action += fmt.Sprintf("\n检测到 %d 个使用独立登录目录的进程，将保留运行。", len(s.isolated))
	}
	return fmt.Sprintf("将执行：%s。\n\n%s\n\n操作期间请不要启动新的 Codex 任务。登录数据仅在本机加密保存。\n\n继续吗？", label, action)
}
