package main

import (
	"bytes"
	"encoding/binary"
	"fyne.io/systray"
	"golang.org/x/sys/windows"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"
)

func affectsLogin(buf []byte) bool {
	for len(buf) >= 12 {
		next := int(binary.LittleEndian.Uint32(buf))
		n := int(binary.LittleEndian.Uint32(buf[8:]))
		if n > len(buf)-12 || n%2 != 0 {
			return true
		}
		if n == 18 {
			var name [9]uint16
			for i := range name {
				name[i] = binary.LittleEndian.Uint16(buf[12+2*i:])
			}
			if strings.EqualFold(windows.UTF16ToString(name[:]), "auth.json") {
				return true
			}
		}
		if next == 0 {
			return false
		}
		if next < 12 || next > len(buf) {
			return true
		}
		buf = buf[next:]
	}
	return true
}
func watch(dir string, events chan<- bool) {
	p, e := windows.UTF16PtrFromString(dir)
	if e != nil {
		events <- false
		return
	}
	for {
		h, e := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if e == nil {
			// ReadDirectoryChangesW requires a DWORD-aligned buffer.
			var aligned [4096]uint32
			buf := unsafe.Slice((*byte)(unsafe.Pointer(&aligned[0])), 16384)
			events <- true
			for {
				var n uint32
				e = windows.ReadDirectoryChanges(h, &buf[0], uint32(len(buf)), false, windows.FILE_NOTIFY_CHANGE_FILE_NAME|windows.FILE_NOTIFY_CHANGE_LAST_WRITE, &n, nil, 0)
				if e != nil {
					break
				}
				if affectsLogin(buf[:n]) {
					select {
					case events <- true:
					default:
					}
				}
			}
			windows.CloseHandle(h)
		}
		events <- false
		time.Sleep(15 * time.Second)
	}
}
func ready(m manager) {
	systray.SetIcon(icon)
	systray.SetTooltip("Codex 账号切换器")
	status := systray.AddMenuItem("正在读取账号…", "")
	status.Disable()
	state := systray.AddMenuItem("", "")
	state.Disable()
	systray.AddSeparator()
	add := systray.AddMenuItem("保存当前登录 / 添加账号", "")
	restore := systray.AddMenuItem("恢复上次切换前登录", "")
	folder := systray.AddMenuItem("打开切换器文件夹", "")
	quit := systray.AddMenuItem("退出切换器", "")
	systray.AddSeparator()
	header := systray.AddMenuItem("切换账号 · 最近保存时间", "")
	header.Disable()
	items := map[string]*systray.MenuItem{}
	choose := make(chan account, 1)
	online := false
	refresh := func() {
		data, _ := m.active()
		a, e := identify(data)
		label := a.title()
		if e != nil {
			label = "未识别"
		}
		status.SetTitle("当前账号  " + strings.ReplaceAll(label, "&", "&&"))
		accounts, err := m.list()
		for _, it := range items {
			it.Disable()
		}
		for _, p := range accounts {
			key := p.Email + "\x00" + p.ID
			it := items[key]
			if it == nil {
				it = systray.AddMenuItem(p.Email, "")
				items[key] = it
				go func() {
					for range it.ClickedCh {
						select {
						case choose <- p:
						default:
						}
					}
				}()
			}
			title := strings.ReplaceAll(p.title(), "&", "&&")
			if info, e := fileTime(m.profilePath(p.Email, p.ID)); e == nil {
				title += "    " + info.Format("01-02 15:04")
			}
			if time.Now().After(p.Expires) {
				title += " · 需续期"
			}
			if p.Email == a.Email && p.ID == a.ID {
				title = "✓ " + title
			} else {
				it.Enable()
			}
			it.SetTitle(title)
		}
		if err != nil {
			state.SetTitle(err.Error())
		}
	}
	syncLogin := func() {
		e := m.syncCurrent(false)
		if e != nil {
			state.SetTitle(e.Error())
		} else if online {
			state.SetTitle("自动同步已开启 · 已保存")
		} else {
			state.SetTitle("已保存 · 等待监听")
		}
		refresh()

	}
	syncLogin()
	events := make(chan bool, 16)
	go watch(m.workHome, events)
	go func() {
		var delay <-chan time.Time
		for {
			select {
			case ok := <-events:
				online = ok
				if !ok {
					delay = nil
					state.SetTitle("监听中断，15 秒后重试")
				} else {
					delay = time.After(time.Second)
				}
			case <-delay:
				delay = nil
				syncLogin()
			case <-add.ClickedCh:
				data, e := m.active()
				a, err := identify(data)
				if e != nil {
					warn("未读到桌面登录")
					continue
				}
				if err != nil {
					warn("未识别完整登录：" + err.Error())
					continue
				}
				if confirm("将当前登录加密保存为以下账号？\n\n" + a.title()) {
					now, e := m.active()
					if e != nil || !bytes.Equal(data, now) {
						warn("当前登录已更改，请重试")
						continue
					}
					if err = m.save(data, true); err != nil {
						warn(err.Error())
					} else {
						syncLogin()
					}
				}
			case p := <-choose:
				operate(m, "切换到 "+p.title(), func() (string, error) {
					_, e := m.switchTo(p.Email, p.ID)
					return "已使用 " + p.title() + " 的登录副本。", e
				}, refresh)
				syncLogin()
			case <-restore.ClickedCh:
				operate(m, "恢复上次切换前登录", func() (string, error) { return "已恢复最近的登录备份。", m.restoreLatest() }, refresh)
				syncLogin()
			case <-folder.ClickedCh:
				_ = exec.Command("explorer.exe", filepath.Dir(m.dataRoot)).Start()
			case <-quit.ClickedCh:
				systray.Quit()
				return
			}
		}
	}()
}
func fileTime(path string) (time.Time, error) {
	i, e := os.Stat(path)
	if e != nil {
		return time.Time{}, e
	}
	return i.ModTime(), nil
}
