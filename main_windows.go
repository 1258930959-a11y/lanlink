//go:build windows

package main

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

//go:embed assets/icon.png
var iconPNG []byte

type appUI struct {
	settings appSettings
	adapters []adapterInfo
	files    []FileEntry

	mw              *walk.MainWindow
	statusLabel     *walk.Label
	connectionLabel *walk.Label
	roleCombo       *walk.ComboBox
	adapterCombo    *walk.ComboBox
	setupButton     *walk.PushButton
	restoreButton   *walk.PushButton
	testButton      *walk.PushButton
	discoverButton  *walk.PushButton

	peerEdit        *walk.LineEdit
	sendCodeEdit    *walk.LineEdit
	fileList        *walk.ListBox
	fileTotalLabel  *walk.Label
	sendButton      *walk.PushButton
	cancelSendBtn   *walk.PushButton
	sendProgress    *walk.ProgressBar
	sendProgressLbl *walk.Label

	destEdit        *walk.LineEdit
	recvCodeEdit    *walk.LineEdit
	discoveryCheck  *walk.CheckBox
	receiverStatus  *walk.Label
	receiveButton   *walk.PushButton
	stopReceiveBtn  *walk.PushButton
	recvProgress    *walk.ProgressBar
	recvProgressLbl *walk.Label

	portEdit          *walk.LineEdit
	bufferCombo       *walk.ComboBox
	autoStartCheck    *walk.CheckBox
	openFolderCheck   *walk.CheckBox
	settingsDiscovery *walk.CheckBox

	logEdit *walk.TextEdit
	logMu   sync.Mutex
	logText strings.Builder

	sendCancel    context.CancelFunc
	receiveCancel context.CancelFunc
	activeRecv    *receiver
	busyMu        sync.Mutex
	sending       bool
	receiving     bool
}

func main() {
	if len(os.Args) > 1 {
		if code, handled := runHeadless(os.Args[1:]); handled {
			os.Exit(code)
		}
	}
	if len(os.Args) > 1 && (os.Args[1] == "--setup" || os.Args[1] == "--restore") {
		os.Exit(runAdminAction(os.Args[1:]))
	}
	settings := loadSettings()
	ui := &appUI{settings: settings}
	if err := ui.run(); err != nil {
		walk.MsgBox(nil, "LanLink", "启动失败："+err.Error(), walk.MsgBoxIconError)
		os.Exit(1)
	}
}

func parseAdminArgs(args []string) (action, role, alias string, port int) {
	port = defaultPort
	action = strings.TrimPrefix(args[0], "--")
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--adapter":
			if i+1 < len(args) {
				alias = args[i+1]
				i++
			}
		case "--port":
			if i+1 < len(args) {
				port, _ = strconv.Atoi(args[i+1])
				i++
			}
		default:
			if role == "" {
				role = strings.ToUpper(args[i])
			}
		}
	}
	if port <= 0 {
		port = defaultPort
	}
	return
}

func actionLogPath() string {
	return filepath.Join(settingsDir(), "last-action.log")
}

func writeActionLog(text string) {
	_ = os.MkdirAll(settingsDir(), 0o755)
	_ = os.WriteFile(actionLogPath(), []byte(text), 0o644)
}

func readActionLog() string {
	data, err := os.ReadFile(actionLogPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func runAdminAction(args []string) int {
	action, role, alias, port := parseAdminArgs(args)
	if !isAdmin() {
		msg := "需要管理员权限。请在 LanLink 主窗口点击「配置本机」或「恢复网络」，并确认 UAC。"
		writeActionLog(msg)
		walk.MsgBox(nil, "LanLink", msg, walk.MsgBoxIconWarning)
		return 1
	}
	var output string
	var err error
	if action == "setup" {
		output, err = setupNetwork(role, alias, port)
	} else {
		output, err = restoreNetwork(alias)
	}
	if err != nil {
		text := strings.TrimSpace(output + "\n" + err.Error())
		writeActionLog(text)
		walk.MsgBox(nil, "LanLink", "操作失败：\n"+text, walk.MsgBoxIconError)
		return 1
	}
	writeActionLog(output)
	walk.MsgBox(nil, "LanLink", output, walk.MsgBoxIconInformation)
	return 0
}

func loadWindowIcon() *walk.Icon {
	img, err := png.Decode(bytes.NewReader(iconPNG))
	if err != nil {
		return nil
	}
	icon, err := walk.NewIconFromImage(img)
	if err != nil {
		return nil
	}
	return icon
}

func (ui *appUI) currentRole() string {
	if ui.roleCombo != nil && ui.roleCombo.CurrentIndex() == 1 {
		return "B"
	}
	if ui.settings.Role == "B" && ui.roleCombo == nil {
		return "B"
	}
	return "A"
}

func (ui *appUI) currentPort() int {
	if ui.portEdit != nil {
		port, err := strconv.Atoi(strings.TrimSpace(ui.portEdit.Text()))
		if err == nil && port >= 1024 && port <= 65535 {
			return port
		}
	}
	if ui.settings.Port >= 1024 && ui.settings.Port <= 65535 {
		return ui.settings.Port
	}
	return defaultPort
}

func (ui *appUI) currentBufferSize() int {
	options := []int{1, 2, 4, 8, 16}
	if ui.bufferCombo != nil {
		index := ui.bufferCombo.CurrentIndex()
		if index >= 0 && index < len(options) {
			return options[index] * 1024 * 1024
		}
	}
	if ui.settings.BufferMB > 0 {
		return ui.settings.BufferMB * 1024 * 1024
	}
	return 4 * 1024 * 1024
}

func (ui *appUI) selectedAdapterAlias() string {
	if ui.adapterCombo != nil {
		index := ui.adapterCombo.CurrentIndex()
		if index >= 0 && index < len(ui.adapters) {
			return ui.adapters[index].Alias
		}
	}
	return ui.settings.AdapterAlias
}

func (ui *appUI) gatherSettings() appSettings {
	settings := ui.settings
	settings.Role = ui.currentRole()
	settings.AdapterAlias = ui.selectedAdapterAlias()
	if ui.peerEdit != nil {
		settings.Peer = strings.TrimSpace(ui.peerEdit.Text())
	}
	settings.Port = ui.currentPort()
	if ui.recvCodeEdit != nil && strings.TrimSpace(ui.recvCodeEdit.Text()) != "" {
		settings.Code = strings.TrimSpace(ui.recvCodeEdit.Text())
	} else if ui.sendCodeEdit != nil {
		settings.Code = strings.TrimSpace(ui.sendCodeEdit.Text())
	}
	if ui.destEdit != nil {
		settings.Destination = strings.TrimSpace(ui.destEdit.Text())
	}
	if ui.discoveryCheck != nil {
		settings.Discovery = ui.discoveryCheck.Checked()
	}
	if ui.autoStartCheck != nil {
		settings.AutoStartReceiver = ui.autoStartCheck.Checked()
	}
	settings.BufferMB = ui.currentBufferSize() / (1024 * 1024)
	if ui.openFolderCheck != nil {
		settings.OpenFolderWhenDone = ui.openFolderCheck.Checked()
	}
	ui.settings = settings
	return settings
}

func (ui *appUI) persistSettings() {
	settings := ui.gatherSettings()
	if err := saveSettings(settings); err != nil {
		ui.log("保存设置失败：" + err.Error())
	}
}

func (ui *appUI) log(message string) {
	line := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), message)
	ui.logMu.Lock()
	ui.logText.WriteString(line + "\r\n")
	ui.logMu.Unlock()
	if ui.mw == nil || ui.logEdit == nil {
		return
	}
	ui.mw.Synchronize(func() {
		if ui.logEdit != nil {
			ui.logEdit.AppendText(line + "\r\n")
		}
	})
}

func (ui *appUI) setStatus(text string) {
	if ui.mw == nil || ui.statusLabel == nil {
		return
	}
	ui.mw.Synchronize(func() {
		if ui.statusLabel != nil {
			ui.statusLabel.SetText(text)
		}
	})
}

func (ui *appUI) updateConnectionLabel() {
	role := ui.currentRole()
	text := fmt.Sprintf("本机 %s · %s  →  对方 %s · 端口 %d",
		role, roleIPs[role], peerIPs[role], ui.currentPort())
	if ui.connectionLabel != nil {
		ui.connectionLabel.SetText(text)
	}
}

func (ui *appUI) refreshAdapters() {
	go func() {
		adapters, err := listAdapters()
		if ui.mw == nil {
			return
		}
		ui.mw.Synchronize(func() {
			if err != nil {
				ui.log("读取网卡失败：" + err.Error())
				return
			}
			ui.adapters = adapters
			items := make([]string, 0, len(adapters))
			selected := 0
			for i, adapter := range adapters {
				ipText := "无 IPv4"
				if len(adapter.IPs) > 0 {
					ipText = strings.Join(adapter.IPs, ", ")
				}
				items = append(items, fmt.Sprintf("%s · %s · %s · %s",
					adapter.Alias, adapter.Status, adapter.LinkSpeed, ipText))
				if adapter.Alias == ui.settings.AdapterAlias {
					selected = i
				}
			}
			if len(items) == 0 {
				items = []string{"未找到有线网卡"}
			}
			if ui.adapterCombo != nil {
				_ = ui.adapterCombo.SetModel(items)
				_ = ui.adapterCombo.SetCurrentIndex(selected)
			}
			if len(adapters) == 0 {
				ui.log("未找到有线网卡：请确认网线已插好，或 USB 网卡驱动已安装。")
				ui.setStatus("未找到有线网卡")
			} else {
				ui.log(fmt.Sprintf("检测到 %d 张有线网卡。", len(adapters)))
			}
			ui.updateConnectionLabel()
		})
	}()
}

func (ui *appUI) setNetworkButtonsEnabled(enabled bool) {
	if ui.mw == nil {
		return
	}
	ui.mw.Synchronize(func() {
		for _, button := range []*walk.PushButton{ui.setupButton, ui.restoreButton, ui.testButton, ui.discoverButton} {
			if button != nil {
				button.SetEnabled(enabled)
			}
		}
	})
}

func (ui *appUI) setupClicked() {
	role := ui.currentRole()
	alias := ui.selectedAdapterAlias()
	port := ui.currentPort()
	ui.persistSettings()
	ui.setNetworkButtonsEnabled(false)
	ui.setStatus("正在配置本机为 " + role + " ...")
	ui.log(fmt.Sprintf("开始配置本机为 %s（网卡：%s）", role, alias))
	go func() {
		var output string
		var err error
		if isAdmin() {
			output, err = setupNetwork(role, alias, port)
		} else {
			ui.log("需要管理员权限，正在请求 UAC 确认...")
			_, err = runElevated([]string{"--setup", role, "--adapter", alias, "--port", strconv.Itoa(port)})
			output = readActionLog()
		}
		if output != "" {
			for _, line := range strings.Split(output, "\n") {
				if strings.TrimSpace(line) != "" {
					ui.log(strings.TrimSpace(line))
				}
			}
		}
		ui.setNetworkButtonsEnabled(true)
		ui.refreshAdapters()
		if err != nil {
			ui.setStatus("配置失败")
			ui.log("配置失败：" + err.Error())
			return
		}
		ui.setStatus("已配置为 " + role + " · " + roleIPs[role])
		if ui.settings.AutoStartReceiver {
			ui.mw.Synchronize(func() { ui.startReceive() })
		}
	}()
}

func (ui *appUI) restoreClicked() {
	alias := ui.selectedAdapterAlias()
	ui.persistSettings()
	ui.setNetworkButtonsEnabled(false)
	ui.setStatus("正在恢复网络...")
	ui.log("开始恢复：移除 LanLink 直连 IP 和防火墙规则。")
	go func() {
		var output string
		var err error
		if isAdmin() {
			output, err = restoreNetwork(alias)
		} else {
			ui.log("需要管理员权限，正在请求 UAC 确认...")
			_, err = runElevated([]string{"--restore", "--adapter", alias})
			output = readActionLog()
		}
		if output != "" {
			for _, line := range strings.Split(output, "\n") {
				if strings.TrimSpace(line) != "" {
					ui.log(strings.TrimSpace(line))
				}
			}
		}
		ui.setNetworkButtonsEnabled(true)
		ui.refreshAdapters()
		if err != nil {
			ui.setStatus("恢复失败")
			ui.log("恢复失败：" + err.Error())
			return
		}
		ui.setStatus("网络已恢复")
	}()
}

func (ui *appUI) testClicked() {
	peer := strings.TrimSpace(ui.peerEdit.Text())
	if peer == "" {
		peer = peerIPs[ui.currentRole()]
		ui.peerEdit.SetText(peer)
	}
	port := ui.currentPort()
	ui.setNetworkButtonsEnabled(false)
	ui.setStatus("正在测试连接...")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		hostname, err := testPeer(ctx, peer, port)
		ui.setNetworkButtonsEnabled(true)
		if err != nil {
			ui.setStatus("连接失败")
			ui.log(fmt.Sprintf("测试 %s:%d 失败：%v。请确认对方已开始接收、网线和 A/B 配置正确。", peer, port, err))
			return
		}
		ui.setStatus("连接正常 · " + hostname)
		ui.log(fmt.Sprintf("连接正常：%s 正在运行 LanLink 接收端。", hostname))
	}()
}

func (ui *appUI) discoverClicked() {
	ui.setNetworkButtonsEnabled(false)
	ui.setStatus("正在自动发现...")
	go func() {
		found, err := discoverReceivers(context.Background(), 2500*time.Millisecond)
		ui.setNetworkButtonsEnabled(true)
		if err != nil {
			ui.setStatus("发现失败")
			ui.log("自动发现失败：" + err.Error())
			return
		}
		if len(found) == 0 {
			ui.setStatus("未发现接收端")
			ui.log("没有发现 LanLink 接收端。请先在另一台电脑点击「开始接收」。")
			return
		}
		for _, item := range found {
			ui.log(fmt.Sprintf("发现接收端：%s:%d（%s）", item.IP, item.Port, item.Hostname))
		}
		first := found[0]
		ui.mw.Synchronize(func() {
			if ui.peerEdit != nil {
				ui.peerEdit.SetText(first.IP)
			}
			if ui.portEdit != nil {
				ui.portEdit.SetText(strconv.Itoa(first.Port))
			}
			ui.updateConnectionLabel()
		})
		ui.setStatus("已发现 " + first.Hostname)
	}()
}

func (ui *appUI) refreshFileList() {
	items := make([]string, 0, len(ui.files))
	var total int64
	for _, file := range ui.files {
		items = append(items, fmt.Sprintf("%s    (%s)", file.Rel, humanBytes(float64(file.Size))))
		total += file.Size
	}
	if ui.fileList != nil {
		_ = ui.fileList.SetModel(items)
	}
	if ui.fileTotalLabel != nil {
		ui.fileTotalLabel.SetText(fmt.Sprintf("%d 个文件 · %s", len(ui.files), humanBytes(float64(total))))
	}
}

func (ui *appUI) addPaths(paths []string) {
	if len(paths) == 0 {
		return
	}
	go func() {
		collected, err := collectFiles(paths, ui.log)
		if ui.mw == nil {
			return
		}
		ui.mw.Synchronize(func() {
			if err != nil {
				ui.log("添加失败：" + err.Error())
				return
			}
			existing := map[string]bool{}
			for _, file := range ui.files {
				existing[file.Source+"\x00"+file.Rel] = true
			}
			added := 0
			for _, file := range collected {
				key := file.Source + "\x00" + file.Rel
				if existing[key] {
					continue
				}
				ui.files = append(ui.files, file)
				existing[key] = true
				added++
			}
			sort.Slice(ui.files, func(i, j int) bool { return ui.files[i].Rel < ui.files[j].Rel })
			ui.refreshFileList()
			ui.log(fmt.Sprintf("已添加 %d 个文件。", added))
		})
	}()
}

func (ui *appUI) addFilesClicked() {
	dlg := &walk.FileDialog{
		Title:  "选择要发送的文件",
		Filter: "所有文件 (*.*)|*.*",
	}
	accepted, err := dlg.ShowOpenMultiple(ui.mw)
	if err != nil {
		ui.log("选择文件失败：" + err.Error())
		return
	}
	if accepted {
		ui.addPaths(dlg.FilePaths)
	}
}

func (ui *appUI) addFolderClicked() {
	dlg := &walk.FileDialog{Title: "选择要发送的文件夹"}
	accepted, err := dlg.ShowBrowseFolder(ui.mw)
	if err != nil {
		ui.log("选择文件夹失败：" + err.Error())
		return
	}
	if accepted && dlg.FilePath != "" {
		ui.addPaths([]string{dlg.FilePath})
	}
}

func (ui *appUI) removeSelectedClicked() {
	if ui.fileList == nil {
		return
	}
	indexes := ui.fileList.SelectedIndexes()
	if len(indexes) == 0 {
		return
	}
	sort.Sort(sort.Reverse(sort.IntSlice(indexes)))
	for _, index := range indexes {
		if index >= 0 && index < len(ui.files) {
			ui.files = append(ui.files[:index], ui.files[index+1:]...)
		}
	}
	ui.refreshFileList()
}

func (ui *appUI) clearFilesClicked() {
	ui.files = nil
	ui.refreshFileList()
}

func progressPercent(info ProgressInfo) int {
	if info.Total <= 0 {
		return 1000
	}
	percent := int(info.Done * 1000 / info.Total)
	if percent < 0 {
		return 0
	}
	if percent > 1000 {
		return 1000
	}
	return percent
}

func progressText(info ProgressInfo) string {
	percent := 0.0
	if info.Total > 0 {
		percent = float64(info.Done) * 100 / float64(info.Total)
	}
	fileText := ""
	if info.FileCount > 0 {
		fileText = fmt.Sprintf(" [%d/%d]", info.FileIndex, info.FileCount)
	}
	return fmt.Sprintf("%s%s %.1f%% · %s / %s · %s/s · 剩余 %s",
		info.Label, fileText, percent,
		humanBytes(float64(info.Done)), humanBytes(float64(info.Total)),
		humanBytes(info.Speed), humanDuration(info.ETASeconds))
}

func (ui *appUI) setSendingUI(sending bool) {
	ui.busyMu.Lock()
	ui.sending = sending
	ui.busyMu.Unlock()
	if ui.mw == nil {
		return
	}
	ui.mw.Synchronize(func() {
		if ui.sendButton != nil {
			ui.sendButton.SetEnabled(!sending)
		}
		if ui.cancelSendBtn != nil {
			ui.cancelSendBtn.SetEnabled(sending)
		}
	})
}

func (ui *appUI) startSend() {
	ui.busyMu.Lock()
	already := ui.sending
	ui.busyMu.Unlock()
	if already {
		return
	}
	if len(ui.files) == 0 {
		walk.MsgBox(ui.mw, "LanLink", "先添加要发送的文件或文件夹。", walk.MsgBoxIconInformation)
		return
	}
	peer := strings.TrimSpace(ui.peerEdit.Text())
	if peer == "" {
		peer = peerIPs[ui.currentRole()]
		ui.peerEdit.SetText(peer)
	}
	code := strings.TrimSpace(ui.sendCodeEdit.Text())
	port := ui.currentPort()
	bufferSize := ui.currentBufferSize()
	files := append([]FileEntry(nil), ui.files...)
	ui.persistSettings()
	ctx, cancel := context.WithCancel(context.Background())
	ui.sendCancel = cancel
	ui.setSendingUI(true)
	ui.setStatus("正在发送...")
	if ui.sendProgress != nil {
		ui.sendProgress.SetValue(0)
	}
	go func() {
		err := sendFiles(ctx, peer, files, TransferOptions{
			Port: port, Code: code, BufferSize: bufferSize,
			Logger: ui.log,
			Progress: func(info ProgressInfo) {
				if ui.mw == nil {
					return
				}
				ui.mw.Synchronize(func() {
					if ui.sendProgress != nil {
						ui.sendProgress.SetValue(progressPercent(info))
					}
					if ui.sendProgressLbl != nil {
						ui.sendProgressLbl.SetText(progressText(info))
					}
				})
			},
		})
		ui.setSendingUI(false)
		if err != nil {
			if ctx.Err() != nil {
				ui.setStatus("发送已取消")
				ui.log("发送已取消。对方的 .part 会保留，重新发送即可续传。")
			} else {
				ui.setStatus("发送失败")
				ui.log("发送失败：" + err.Error())
			}
			return
		}
		ui.setStatus("发送完成")
		if ui.mw != nil {
			ui.mw.Synchronize(func() {
				if ui.sendProgress != nil {
					ui.sendProgress.SetValue(1000)
				}
				if ui.sendProgressLbl != nil {
					ui.sendProgressLbl.SetText("发送完成，SHA-256 校验通过。")
				}
			})
		}
	}()
}

func (ui *appUI) cancelSend() {
	if ui.sendCancel != nil {
		ui.sendCancel()
	}
}

func (ui *appUI) setReceivingUI(receiving bool, status string) {
	ui.busyMu.Lock()
	ui.receiving = receiving
	ui.busyMu.Unlock()
	if ui.mw == nil {
		return
	}
	ui.mw.Synchronize(func() {
		if ui.receiveButton != nil {
			ui.receiveButton.SetEnabled(!receiving)
		}
		if ui.stopReceiveBtn != nil {
			ui.stopReceiveBtn.SetEnabled(receiving)
		}
		if ui.receiverStatus != nil && status != "" {
			ui.receiverStatus.SetText(status)
		}
	})
}

func (ui *appUI) startReceive() {
	ui.busyMu.Lock()
	already := ui.receiving
	ui.busyMu.Unlock()
	if already {
		return
	}
	destination := strings.TrimSpace(ui.destEdit.Text())
	if destination == "" {
		destination = defaultSettings().Destination
		ui.destEdit.SetText(destination)
	}
	code := strings.TrimSpace(ui.recvCodeEdit.Text())
	port := ui.currentPort()
	bufferSize := ui.currentBufferSize()
	discovery := ui.discoveryCheck != nil && ui.discoveryCheck.Checked()
	ui.persistSettings()
	ctx, cancel := context.WithCancel(context.Background())
	ui.receiveCancel = cancel
	recv := newReceiver(destination, TransferOptions{
		Port: port, Code: code, BufferSize: bufferSize,
		Logger: ui.log,
		Progress: func(info ProgressInfo) {
			if ui.mw == nil {
				return
			}
			ui.mw.Synchronize(func() {
				if ui.recvProgress != nil {
					ui.recvProgress.SetValue(progressPercent(info))
				}
				if ui.recvProgressLbl != nil {
					ui.recvProgressLbl.SetText(progressText(info))
				}
			})
		},
	}, discovery)
	ui.activeRecv = recv
	ui.setReceivingUI(true, "正在监听...")
	ui.setStatus("接收端已启动")
	if ui.recvProgress != nil {
		ui.recvProgress.SetValue(0)
	}
	go func() {
		err := recv.start(ctx)
		ui.setReceivingUI(false, "未启动")
		if err != nil && ctx.Err() == nil {
			ui.setStatus("接收端出错")
			ui.log("接收端出错：" + err.Error())
			return
		}
		ui.setStatus("接收端已停止")
		ui.log("接收端已停止。")
		if ui.settings.OpenFolderWhenDone {
			_ = openFolder(destination)
		}
	}()
}

func (ui *appUI) stopReceive() {
	if ui.receiveCancel != nil {
		ui.receiveCancel()
	}
	if ui.activeRecv != nil {
		ui.activeRecv.stop()
	}
}

func (ui *appUI) chooseDestinationClicked() {
	dlg := &walk.FileDialog{
		Title:          "选择保存文件夹",
		InitialDirPath: strings.TrimSpace(ui.destEdit.Text()),
	}
	accepted, err := dlg.ShowBrowseFolder(ui.mw)
	if err != nil {
		ui.log("选择保存文件夹失败：" + err.Error())
		return
	}
	if accepted && dlg.FilePath != "" {
		ui.destEdit.SetText(dlg.FilePath)
		ui.persistSettings()
	}
}

func (ui *appUI) openDestinationClicked() {
	destination := strings.TrimSpace(ui.destEdit.Text())
	if destination == "" {
		return
	}
	_ = os.MkdirAll(destination, 0o755)
	if err := openFolder(destination); err != nil {
		ui.log("打开文件夹失败：" + err.Error())
	}
}

func (ui *appUI) saveSettingsClicked() {
	ui.persistSettings()
	ui.updateConnectionLabel()
	ui.log("设置已保存到 " + settingsPath())
	ui.setStatus("设置已保存")
}

func (ui *appUI) resetSettingsClicked() {
	ui.settings = defaultSettings()
	_ = saveSettings(ui.settings)
	ui.mw.Synchronize(func() {
		if ui.roleCombo != nil {
			ui.roleCombo.SetCurrentIndex(0)
		}
		if ui.peerEdit != nil {
			ui.peerEdit.SetText(ui.settings.Peer)
		}
		if ui.sendCodeEdit != nil {
			ui.sendCodeEdit.SetText("")
		}
		if ui.recvCodeEdit != nil {
			ui.recvCodeEdit.SetText("")
		}
		if ui.destEdit != nil {
			ui.destEdit.SetText(ui.settings.Destination)
		}
		if ui.portEdit != nil {
			ui.portEdit.SetText(strconv.Itoa(ui.settings.Port))
		}
		if ui.bufferCombo != nil {
			ui.bufferCombo.SetCurrentIndex(2)
		}
		if ui.discoveryCheck != nil {
			ui.discoveryCheck.SetChecked(true)
		}
		if ui.settingsDiscovery != nil {
			ui.settingsDiscovery.SetChecked(true)
		}
		if ui.autoStartCheck != nil {
			ui.autoStartCheck.SetChecked(false)
		}
		if ui.openFolderCheck != nil {
			ui.openFolderCheck.SetChecked(false)
		}
		ui.updateConnectionLabel()
	})
	ui.log("设置已恢复默认。")
}

func (ui *appUI) clearLogClicked() {
	ui.logMu.Lock()
	ui.logText.Reset()
	ui.logMu.Unlock()
	if ui.logEdit != nil {
		ui.logEdit.SetText("")
	}
}

func (ui *appUI) saveLogClicked() {
	dlg := &walk.FileDialog{
		Title:    "保存日志",
		Filter:   "文本文件 (*.txt)|*.txt|所有文件 (*.*)|*.*",
		FilePath: "LanLink-log.txt",
	}
	accepted, err := dlg.ShowSave(ui.mw)
	if err != nil || !accepted {
		return
	}
	ui.logMu.Lock()
	text := ui.logText.String()
	ui.logMu.Unlock()
	if err := os.WriteFile(dlg.FilePath, []byte(text), 0o644); err != nil {
		ui.log("保存日志失败：" + err.Error())
		return
	}
	ui.log("日志已保存到 " + dlg.FilePath)
}

func (ui *appUI) copyLogClicked() {
	ui.logMu.Lock()
	text := ui.logText.String()
	ui.logMu.Unlock()
	if err := walk.Clipboard().SetText(text); err != nil {
		ui.log("复制日志失败：" + err.Error())
		return
	}
	ui.log("日志已复制到剪贴板。")
}

func bufferIndex(bufferMB int) int {
	options := []int{1, 2, 4, 8, 16}
	for i, option := range options {
		if option == bufferMB {
			return i
		}
	}
	return 2
}

func (ui *appUI) run() error {
	settings := ui.settings
	roleIndex := 0
	if settings.Role == "B" {
		roleIndex = 1
	}
	titleFont := Font{Family: "Microsoft YaHei UI", PointSize: 20, Bold: true}
	subtitleFont := Font{Family: "Microsoft YaHei UI", PointSize: 9}
	sectionFont := Font{Family: "Microsoft YaHei UI", PointSize: 10, Bold: true}
	buttonSize := Size{Width: 118, Height: 34}
	smallButtonSize := Size{Width: 104, Height: 32}

	window := MainWindow{
		AssignTo:   &ui.mw,
		Title:      "LanLink 网线直连传输",
		Icon:       loadWindowIcon(),
		Size:       Size{Width: 1040, Height: 740},
		MinSize:    Size{Width: 920, Height: 640},
		Font:       Font{Family: "Microsoft YaHei UI", PointSize: 10},
		Background: SolidColorBrush{Color: walk.RGB(244, 247, 251)},
		Layout:     VBox{Margins: Margins{Left: 16, Top: 14, Right: 16, Bottom: 14}, Spacing: 10},
		OnDropFiles: func(files []string) {
			ui.addPaths(files)
		},
		Children: []Widget{
			Composite{
				Layout: HBox{MarginsZero: true, Spacing: 12},
				Children: []Widget{
					Composite{
						Layout: VBox{MarginsZero: true, Spacing: 2},
						Children: []Widget{
							Label{
								Text:      "LanLink",
								Font:      titleFont,
								TextColor: walk.RGB(20, 90, 170),
							},
							Label{
								Text:      "两台电脑网线直连 · 大文件传输 · 断点续传 · SHA-256 校验",
								Font:      subtitleFont,
								TextColor: walk.RGB(90, 105, 125),
							},
						},
					},
					HSpacer{},
					Label{
						AssignTo:  &ui.statusLabel,
						Text:      "就绪",
						Font:      sectionFont,
						TextColor: walk.RGB(20, 120, 90),
					},
				},
			},
			GroupBox{
				Title:  "1 · 连接配置",
				Layout: VBox{Margins: Margins{Left: 12, Top: 10, Right: 12, Bottom: 12}, Spacing: 8},
				Children: []Widget{
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							Label{Text: "本机角色"},
							ComboBox{
								AssignTo:     &ui.roleCombo,
								Model:        []string{"A · 192.168.50.1", "B · 192.168.50.2"},
								CurrentIndex: roleIndex,
								MinSize:      Size{Width: 190, Height: 30},
								OnCurrentIndexChanged: func() {
									role := ui.currentRole()
									if ui.peerEdit != nil {
										peer := strings.TrimSpace(ui.peerEdit.Text())
										if peer == "" || peer == roleIPs["A"] || peer == roleIPs["B"] {
											ui.peerEdit.SetText(peerIPs[role])
										}
									}
									ui.updateConnectionLabel()
								},
							},
							Label{Text: "有线网卡"},
							ComboBox{
								AssignTo:      &ui.adapterCombo,
								Model:         []string{"正在检测网卡..."},
								CurrentIndex:  0,
								MinSize:       Size{Width: 380, Height: 30},
								StretchFactor: 1,
								OnCurrentIndexChanged: func() {
									ui.settings.AdapterAlias = ui.selectedAdapterAlias()
								},
							},
							PushButton{
								Text:      "刷新网卡",
								MinSize:   smallButtonSize,
								OnClicked: func() { ui.refreshAdapters() },
							},
						},
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							PushButton{
								AssignTo:  &ui.setupButton,
								Text:      "配置本机",
								MinSize:   buttonSize,
								Font:      sectionFont,
								OnClicked: func() { ui.setupClicked() },
							},
							PushButton{
								AssignTo:  &ui.restoreButton,
								Text:      "恢复网络",
								MinSize:   buttonSize,
								OnClicked: func() { ui.restoreClicked() },
							},
							PushButton{
								AssignTo:  &ui.testButton,
								Text:      "测试连接",
								MinSize:   buttonSize,
								OnClicked: func() { ui.testClicked() },
							},
							PushButton{
								AssignTo:  &ui.discoverButton,
								Text:      "自动发现",
								MinSize:   buttonSize,
								OnClicked: func() { ui.discoverClicked() },
							},
							HSpacer{},
							Label{
								AssignTo:  &ui.connectionLabel,
								Text:      "本机 A · 192.168.50.1  →  对方 192.168.50.2",
								TextColor: walk.RGB(90, 105, 125),
							},
						},
					},
				},
			},
			TabWidget{
				StretchFactor: 1,
				Pages: []TabPage{
					{
						Title:  "2 · 发送文件",
						Layout: VBox{Margins: Margins{Left: 14, Top: 12, Right: 14, Bottom: 14}, Spacing: 10},
						Children: []Widget{
							Composite{
								Layout: HBox{MarginsZero: true, Spacing: 8},
								Children: []Widget{
									Label{Text: "对方 IP"},
									LineEdit{
										AssignTo: &ui.peerEdit,
										Text:     settings.Peer,
										MinSize:  Size{Width: 190, Height: 30},
									},
									Label{Text: "配对码"},
									LineEdit{
										AssignTo:  &ui.sendCodeEdit,
										Text:      settings.Code,
										CueBanner: "接收端没设就留空",
										MinSize:   Size{Width: 190, Height: 30},
									},
									HSpacer{},
									Label{
										AssignTo:  &ui.fileTotalLabel,
										Text:      "0 个文件 · 0 B",
										Font:      sectionFont,
										TextColor: walk.RGB(20, 90, 170),
									},
								},
							},
							Composite{
								Layout: HBox{MarginsZero: true, Spacing: 8},
								Children: []Widget{
									PushButton{Text: "添加文件", MinSize: smallButtonSize, OnClicked: func() { ui.addFilesClicked() }},
									PushButton{Text: "添加文件夹", MinSize: smallButtonSize, OnClicked: func() { ui.addFolderClicked() }},
									PushButton{Text: "移除选中", MinSize: smallButtonSize, OnClicked: func() { ui.removeSelectedClicked() }},
									PushButton{Text: "清空列表", MinSize: smallButtonSize, OnClicked: func() { ui.clearFilesClicked() }},
									HSpacer{},
									Label{
										Text:      "也可以把文件或文件夹直接拖进窗口",
										TextColor: walk.RGB(90, 105, 125),
									},
								},
							},
							ListBox{
								AssignTo:       &ui.fileList,
								Model:          []string{},
								MultiSelection: true,
								StretchFactor:  1,
								MinSize:        Size{Height: 180},
							},
							Composite{
								Layout: HBox{MarginsZero: true, Spacing: 8},
								Children: []Widget{
									PushButton{
										AssignTo:  &ui.sendButton,
										Text:      "开始发送",
										MinSize:   buttonSize,
										Font:      sectionFont,
										OnClicked: func() { ui.startSend() },
									},
									PushButton{
										AssignTo:  &ui.cancelSendBtn,
										Text:      "取消发送",
										MinSize:   buttonSize,
										Enabled:   false,
										OnClicked: func() { ui.cancelSend() },
									},
									ProgressBar{
										AssignTo:      &ui.sendProgress,
										MinValue:      0,
										MaxValue:      1000,
										StretchFactor: 1,
										MinSize:       Size{Height: 24},
									},
								},
							},
							Label{
								AssignTo:  &ui.sendProgressLbl,
								Text:      "等待发送。对方先点「开始接收」，再点这里发送。",
								TextColor: walk.RGB(90, 105, 125),
							},
						},
					},
					{
						Title:  "2 · 接收文件",
						Layout: VBox{Margins: Margins{Left: 14, Top: 12, Right: 14, Bottom: 14}, Spacing: 12},
						Children: []Widget{
							Composite{
								Layout: HBox{MarginsZero: true, Spacing: 8},
								Children: []Widget{
									Label{Text: "保存文件夹"},
									LineEdit{
										AssignTo:      &ui.destEdit,
										Text:          settings.Destination,
										StretchFactor: 1,
										MinSize:       Size{Height: 30},
									},
									PushButton{Text: "选择", MinSize: smallButtonSize, OnClicked: func() { ui.chooseDestinationClicked() }},
									PushButton{Text: "打开文件夹", MinSize: smallButtonSize, OnClicked: func() { ui.openDestinationClicked() }},
								},
							},
							Composite{
								Layout: HBox{MarginsZero: true, Spacing: 8},
								Children: []Widget{
									Label{Text: "配对码"},
									LineEdit{
										AssignTo:  &ui.recvCodeEdit,
										Text:      settings.Code,
										CueBanner: "可留空；设置后发送方必须填相同",
										MinSize:   Size{Width: 260, Height: 30},
									},
									CheckBox{
										AssignTo: &ui.discoveryCheck,
										Text:     "允许自动发现",
										Checked:  settings.Discovery,
										OnCheckedChanged: func() {
											if ui.settingsDiscovery != nil && ui.settingsDiscovery.Checked() != ui.discoveryCheck.Checked() {
												ui.settingsDiscovery.SetChecked(ui.discoveryCheck.Checked())
											}
										},
									},
									HSpacer{},
									Label{
										AssignTo:  &ui.receiverStatus,
										Text:      "未启动",
										Font:      sectionFont,
										TextColor: walk.RGB(90, 105, 125),
									},
								},
							},
							Composite{
								Layout: HBox{MarginsZero: true, Spacing: 8},
								Children: []Widget{
									PushButton{
										AssignTo:  &ui.receiveButton,
										Text:      "开始接收",
										MinSize:   buttonSize,
										Font:      sectionFont,
										OnClicked: func() { ui.startReceive() },
									},
									PushButton{
										AssignTo:  &ui.stopReceiveBtn,
										Text:      "停止接收",
										MinSize:   buttonSize,
										Enabled:   false,
										OnClicked: func() { ui.stopReceive() },
									},
									ProgressBar{
										AssignTo:      &ui.recvProgress,
										MinValue:      0,
										MaxValue:      1000,
										StretchFactor: 1,
										MinSize:       Size{Height: 24},
									},
								},
							},
							Label{
								AssignTo:  &ui.recvProgressLbl,
								Text:      "点击「开始接收」后，保持窗口打开，等待对方发送。",
								TextColor: walk.RGB(90, 105, 125),
							},
							VSpacer{},
							Label{
								Text:      "接收中的文件会先保存为 .part，SHA-256 校验通过后才改成正式文件；中途断开可断点续传，同名不同内容不会覆盖原文件。",
								TextColor: walk.RGB(90, 105, 125),
							},
						},
					},
					{
						Title:  "设置",
						Layout: VBox{Margins: Margins{Left: 14, Top: 12, Right: 14, Bottom: 14}, Spacing: 12},
						Children: []Widget{
							Composite{
								Layout: HBox{MarginsZero: true, Spacing: 8},
								Children: []Widget{
									Label{Text: "传输端口", MinSize: Size{Width: 130}},
									LineEdit{
										AssignTo: &ui.portEdit,
										Text:     strconv.Itoa(settings.Port),
										MinSize:  Size{Width: 140, Height: 30},
										MaxSize:  Size{Width: 140, Height: 30},
										OnTextChanged: func() {
											ui.updateConnectionLabel()
										},
									},
									Label{Text: "默认 50001。两台电脑必须一致，改完重新配置本机放行防火墙。", TextColor: walk.RGB(90, 105, 125)},
								},
							},
							Composite{
								Layout: HBox{MarginsZero: true, Spacing: 8},
								Children: []Widget{
									Label{Text: "传输缓冲", MinSize: Size{Width: 130}},
									ComboBox{
										AssignTo:     &ui.bufferCombo,
										Model:        []string{"1 MB", "2 MB", "4 MB（推荐）", "8 MB", "16 MB"},
										CurrentIndex: bufferIndex(settings.BufferMB),
										MinSize:      Size{Width: 190, Height: 30},
										MaxSize:      Size{Width: 190, Height: 30},
									},
									Label{Text: "大文件用 4 MB 足够；老电脑或机械硬盘可试 1–2 MB。", TextColor: walk.RGB(90, 105, 125)},
								},
							},
							CheckBox{
								AssignTo:  &ui.settingsDiscovery,
								Alignment: AlignHNearVCenter,
								Text:      "允许对方通过 UDP 自动发现本机（端口 50002）",
								Checked:   settings.Discovery,
								OnCheckedChanged: func() {
									if ui.discoveryCheck != nil && ui.discoveryCheck.Checked() != ui.settingsDiscovery.Checked() {
										ui.discoveryCheck.SetChecked(ui.settingsDiscovery.Checked())
									}
								},
							},
							CheckBox{
								AssignTo:  &ui.autoStartCheck,
								Alignment: AlignHNearVCenter,
								Text:      "配置本机成功后自动开始接收",
								Checked:   settings.AutoStartReceiver,
							},
							CheckBox{
								AssignTo:  &ui.openFolderCheck,
								Alignment: AlignHNearVCenter,
								Text:      "停止接收后打开保存文件夹",
								Checked:   settings.OpenFolderWhenDone,
							},
							Composite{
								Layout: HBox{MarginsZero: true, Spacing: 8},
								Children: []Widget{
									PushButton{Text: "保存设置", MinSize: buttonSize, MaxSize: buttonSize, Font: sectionFont, OnClicked: func() { ui.saveSettingsClicked() }},
									PushButton{Text: "恢复默认", MinSize: buttonSize, MaxSize: buttonSize, OnClicked: func() { ui.resetSettingsClicked() }},
									HSpacer{},
								},
							},
							VSpacer{},
							Label{
								Text:      "协议：TCP 传输（支持 IPv4 / IPv6 / 主机名）+ UDP 自动发现。Intel、AMD、Realtek 等不同品牌电脑和网卡都能互通，速度取两端网卡、网线和硬盘中的短板。",
								TextColor: walk.RGB(90, 105, 125),
							},
							Label{
								Text:      "安全：配对码只防误连，不加密内容。只在直连网线或可信局域网中使用，不要把接收端口暴露到互联网。",
								TextColor: walk.RGB(160, 90, 20),
							},
						},
					},
					{
						Title:  "日志",
						Layout: VBox{Margins: Margins{Left: 14, Top: 12, Right: 14, Bottom: 14}, Spacing: 10},
						Children: []Widget{
							TextEdit{
								AssignTo:      &ui.logEdit,
								ReadOnly:      true,
								VScroll:       true,
								StretchFactor: 1,
								Font:          Font{Family: "Microsoft YaHei UI", PointSize: 9},
							},
							Composite{
								Layout: HBox{MarginsZero: true, Spacing: 8},
								Children: []Widget{
									PushButton{Text: "复制日志", MinSize: smallButtonSize, OnClicked: func() { ui.copyLogClicked() }},
									PushButton{Text: "保存日志", MinSize: smallButtonSize, OnClicked: func() { ui.saveLogClicked() }},
									PushButton{Text: "清空日志", MinSize: smallButtonSize, OnClicked: func() { ui.clearLogClicked() }},
								},
							},
						},
					},
				},
			},
			Label{
				Text:      "用法：两台电脑插好网线 → 一台配置 A、另一台配置 B → 接收方开始接收 → 发送方拖入文件开始发送。用完点「恢复网络」清理。",
				Font:      subtitleFont,
				TextColor: walk.RGB(90, 105, 125),
			},
		},
	}

	if err := window.Create(); err != nil {
		return err
	}
	ui.mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		ui.persistSettings()
		ui.stopReceive()
		ui.cancelSend()
	})
	ui.updateConnectionLabel()
	ui.refreshFileList()
	ui.log("LanLink 已启动。Intel / AMD 电脑都能互通，CPU 品牌不影响以太网传输。")
	ui.log("先插网线：一台选 A 配置，另一台选 B 配置；然后接收方开始接收，发送方开始发送。")
	ui.refreshAdapters()
	ui.mw.Run()
	return nil
}
