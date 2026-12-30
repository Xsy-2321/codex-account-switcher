# Codex Account Switcher

在 Windows 系统托盘中切换 Codex 桌面端的 ChatGPT 登录。同一邮箱下的个人账号和不同工作空间可以分别保存。切换器只替换当前登录文件，所有账号仍共用这台电脑上的 Codex 配置、本地历史和记忆。

这是非官方工具。请只使用你有权访问的账号。**切换前请先完成正在运行的任务**，程序会请求关闭 Codex 桌面端。

## 构建

准备 Windows、Go 1.26 或更高版本，以及使用文件登录的 Codex 桌面端。在仓库根目录打开 PowerShell，运行以下命令。

```powershell
go test ./...
go vet ./...
go build -trimpath -ldflags="-H windowsgui -s -w" -o CodexAccountSwitcher.exe .
```

把生成的 `CodexAccountSwitcher.exe` 放到只有自己使用、可以写入且不会同步到云端的文件夹，再双击启动。程序会在 EXE 旁边创建 `data` 目录。

## 第一次使用

1. 在 Codex 桌面端登录。右键任务栏右下角的切换器图标，选择「保存当前登录 / 添加账号」，核对邮箱和工作空间后确认。
2. 添加其他账号时，可以使用下方的独立登录方式。请勿把他人提供的登录文件导入切换器。
3. 在托盘菜单中选择目标账号并确认。勾选项是当前账号，右侧时间是本机副本的最近写入时间。若仍有 Codex 命令行或编辑器任务在运行，切换器会停止操作。
4. 切换器会在替换登录前保存加密备份，完成后请求重新打开桌面端。需要回退时，选择「恢复上次切换前登录」。

### 独立登录并导入

安装了 Codex CLI 时，可以在单独的 PowerShell 窗口中给另一个账号登录，保留桌面端的当前会话。先退出托盘切换器，在 EXE 所在目录执行以下命令。

```powershell
$loginDir = New-Item -ItemType Directory -Path (Join-Path $env:TEMP ([guid]::NewGuid().ToString()))
$env:CODEX_HOME = $loginDir.FullName
Set-Content -LiteralPath (Join-Path $env:CODEX_HOME 'config.toml') -Value 'cli_auth_credentials_store = "file"' -Encoding ascii
codex login
```

网页登录成功后，在同一窗口运行以下命令。核对弹窗中的账号信息，确认保存。

```powershell
Start-Process -FilePath '.\CodexAccountSwitcher.exe' -ArgumentList ('-import "' + (Join-Path $env:CODEX_HOME 'auth.json') + '"') -Wait
Write-Output $loginDir.FullName
```

临时目录中有明文登录文件。请核对输出的路径，删除这次新建的临时目录并关闭该 PowerShell 窗口，然后重新启动切换器。不要把临时目录或其中的文件发给别人。

## 数据与兼容性

- 切换器固定读取当前 Windows 用户目录下的 `.codex\auth.json`，切换前还会检查 `.codex\config.toml` 和受管设置。仅支持 ChatGPT 文件登录，不支持系统密钥环或 API 密钥登录。
- `data/accounts` 保存登录副本，`data/backups` 保存切换前的备份。两者均使用当前 Windows 用户的 DPAPI 加密。能以该用户身份运行的程序仍可能解密这些数据。不要分享整个程序目录、登录文件、加密副本、备份或带有邮箱的托盘截图。
- 切换器运行时会监听登录文件的变化，自动同步已登记的账号。它不会主动刷新令牌或查询额度。「需续期」取自本地访问令牌的到期时间。服务器已撤销的会话需要重新登录，恢复备份无法让它生效。
- 默认测试使用临时目录和合成数据。仓库的 `.gitignore` 仅放行列出的项目文件。添加新源码时，请先核对内容并更新清单。

## 致谢

托盘菜单使用 [fyne.io/systray](https://pkg.go.dev/fyne.io/systray)，Windows 接口使用 [golang.org/x/sys/windows](https://pkg.go.dev/golang.org/x/sys/windows)。设计参考了 `claude-account-switcher`。相关第三方许可证见 [licenses](licenses/)。
