//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

type adapterInfo struct {
	Name        string   `json:"Name"`
	Alias       string   `json:"Alias"`
	Description string   `json:"Description"`
	Status      string   `json:"Status"`
	LinkSpeed   string   `json:"LinkSpeed"`
	IfIndex     int      `json:"IfIndex"`
	IPs         []string `json:"IPs"`
}

func psQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func runPowerShell(script string) (string, error) {
	fullScript := "[Console]::OutputEncoding=[Text.Encoding]::UTF8; $OutputEncoding=[Text.Encoding]::UTF8; " + script
	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", fullScript)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	output, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err != nil {
		if text != "" {
			return text, fmt.Errorf("%s", text)
		}
		return text, err
	}
	return text, nil
}

func listAdapters() ([]adapterInfo, error) {
	script := `
$ErrorActionPreference = 'Stop'
$adapters = @(Get-NetAdapter -Physical -ErrorAction SilentlyContinue | Where-Object {
    $_.InterfaceType -eq 6 -or $_.PhysicalMediaType -match '802\.3' -or $_.MediaType -match '802\.3'
} | Sort-Object @{Expression={if ($_.Status -eq 'Up') {0} else {1}}}, Name | ForEach-Object {
    [PSCustomObject]@{
        Name = $_.Name
        Alias = $_.InterfaceAlias
        Description = $_.InterfaceDescription
        Status = [string]$_.Status
        LinkSpeed = [string]$_.LinkSpeed
        IfIndex = [int]$_.ifIndex
        IPs = @(Get-NetIPAddress -InterfaceIndex $_.ifIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue | ForEach-Object { $_.IPAddress })
    }
})
ConvertTo-Json -InputObject $adapters -Depth 4 -Compress
`
	output, err := runPowerShell(script)
	if err != nil {
		return nil, err
	}
	if output == "" || output == "null" {
		return nil, nil
	}
	var adapters []adapterInfo
	if err := json.Unmarshal([]byte(output), &adapters); err == nil {
		return adapters, nil
	}
	var single adapterInfo
	if err := json.Unmarshal([]byte(output), &single); err != nil {
		return nil, fmt.Errorf("cannot parse adapter list: %w", err)
	}
	return []adapterInfo{single}, nil
}

func isAdmin() bool {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return false
	}
	defer token.Close()
	return token.IsElevated()
}

func setupNetwork(role, alias string, port int) (string, error) {
	role = strings.ToUpper(role)
	localIP, ok := roleIPs[role]
	if !ok {
		return "", fmt.Errorf("role must be A or B")
	}
	peerIP := peerIPs[role]
	script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$role = %s
$localIp = %s
$peerIp = %s
$requestedAlias = %s
$port = %d
$adapters = @(Get-NetAdapter -Physical -ErrorAction SilentlyContinue | Where-Object {
    $_.InterfaceType -eq 6 -or $_.PhysicalMediaType -match '802\.3' -or $_.MediaType -match '802\.3'
})
if ($adapters.Count -eq 0) { throw '没有找到有线网卡。请确认网线已插好，或 USB 网卡驱动已安装。' }
$adapter = $null
if ($requestedAlias) {
    $adapter = $adapters | Where-Object { $_.InterfaceAlias -eq $requestedAlias -or $_.Name -eq $requestedAlias } | Select-Object -First 1
    if (-not $adapter) { throw "找不到指定网卡：$requestedAlias" }
} else {
    $up = @($adapters | Where-Object { $_.Status -eq 'Up' })
    if ($up.Count -gt 0) { $adapter = $up[0] } else { $adapter = $adapters[0] }
}
$existingElsewhere = @(Get-NetIPAddress -AddressFamily IPv4 -IPAddress $localIp -ErrorAction SilentlyContinue | Where-Object { $_.InterfaceIndex -ne $adapter.ifIndex })
if ($existingElsewhere.Count -gt 0) {
    $where = ($existingElsewhere | ForEach-Object { $_.InterfaceAlias }) -join ', '
    throw "$localIp 已被其他网卡占用：$where"
}
$stateDir = Join-Path $env:LOCALAPPDATA 'LanLink'
if (-not (Test-Path -LiteralPath $stateDir)) { New-Item -ItemType Directory -Path $stateDir -Force | Out-Null }
$before = @(Get-NetIPAddress -InterfaceIndex $adapter.ifIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue | ForEach-Object { "$($_.IPAddress)/$($_.PrefixLength)" })
@{
    version = 1; role = $role; localIp = $localIp; peerIp = $peerIp
    interfaceAlias = $adapter.InterfaceAlias; interfaceIndex = $adapter.ifIndex
    addressesBefore = $before; port = $port; configuredAt = (Get-Date).ToString('o')
} | ConvertTo-Json -Depth 5 | Set-Content -LiteralPath (Join-Path $stateDir 'state.json') -Encoding UTF8
$already = @(Get-NetIPAddress -InterfaceIndex $adapter.ifIndex -AddressFamily IPv4 -IPAddress $localIp -ErrorAction SilentlyContinue)
if ($already.Count -eq 0) {
    New-NetIPAddress -InterfaceIndex $adapter.ifIndex -IPAddress $localIp -PrefixLength 24 -AddressFamily IPv4 | Out-Null
    Write-Output "已添加直连 IP：$localIp/24（不删除原有 DHCP/APIPA 地址）"
} else {
    Write-Output "直连 IP 已存在：$localIp/24"
}
try {
    $profile = Get-NetConnectionProfile -InterfaceIndex $adapter.ifIndex -ErrorAction Stop
    if ($profile.NetworkCategory -ne 'Private') {
        Set-NetConnectionProfile -InterfaceIndex $adapter.ifIndex -NetworkCategory Private -ErrorAction Stop
    }
    Write-Output '网络类别已设为专用。'
} catch {
    Write-Output "警告：无法自动把网络类别设为专用：$($_.Exception.Message)"
}
try {
    $oldRules = @(Get-NetFirewallRule -DisplayName 'LanLink Transfer*' -ErrorAction SilentlyContinue)
    foreach ($oldRule in $oldRules) { Remove-NetFirewallRule -Name $oldRule.Name -ErrorAction SilentlyContinue }
    New-NetFirewallRule -DisplayName "LanLink Transfer TCP $port" -Direction Inbound -Action Allow -Protocol TCP -LocalPort $port -RemoteAddress '192.168.50.0/24' -Profile Private | Out-Null
    New-NetFirewallRule -DisplayName 'LanLink Transfer UDP 50002' -Direction Inbound -Action Allow -Protocol UDP -LocalPort 50002 -RemoteAddress '192.168.50.0/24' -Profile Private | Out-Null
    Write-Output "防火墙已放行直连网段 192.168.50.0/24 的 TCP $port 和 UDP 50002。"
} catch {
    Write-Output "警告：Windows 防火墙规则创建失败：$($_.Exception.Message)"
    Write-Output '如果装有卡巴斯基等第三方防火墙，请手动允许 LanLink 在专用网络通信。'
}
Write-Output "配置完成：本机角色 $role，网卡 $($adapter.InterfaceAlias)，链路速率 $($adapter.LinkSpeed)，状态 $($adapter.Status)"
Write-Output "本机 IP：$localIp；对方 IP：$peerIp"
`, psQuote(role), psQuote(localIP), psQuote(peerIP), psQuote(alias), port)
	return runPowerShell(script)
}

func restoreNetwork(alias string) (string, error) {
	script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$requestedAlias = %s
$removed = 0
$addresses = @(Get-NetIPAddress -AddressFamily IPv4 -ErrorAction SilentlyContinue | Where-Object { $_.IPAddress -in @('192.168.50.1', '192.168.50.2') })
if ($requestedAlias) { $addresses = @($addresses | Where-Object { $_.InterfaceAlias -eq $requestedAlias }) }
foreach ($address in $addresses) {
    Remove-NetIPAddress -InterfaceIndex $address.InterfaceIndex -IPAddress $address.IPAddress -AddressFamily IPv4 -Confirm:$false -ErrorAction SilentlyContinue
    Write-Output "已移除 $($address.IPAddress)/24（网卡：$($address.InterfaceAlias)）"
    $removed++
}
try {
    $rules = @(Get-NetFirewallRule -DisplayName 'LanLink Transfer*' -ErrorAction SilentlyContinue)
    foreach ($rule in $rules) { Remove-NetFirewallRule -Name $rule.Name -ErrorAction SilentlyContinue }
    if ($rules.Count -gt 0) { Write-Output "已移除 $($rules.Count) 条 LanLink 防火墙规则。" }
} catch {
    Write-Output "警告：防火墙规则清理失败：$($_.Exception.Message)"
}
$statePath = Join-Path $env:LOCALAPPDATA 'LanLink\state.json'
if (Test-Path -LiteralPath $statePath) { Remove-Item -LiteralPath $statePath -Force -ErrorAction SilentlyContinue }
if ($removed -eq 0) { Write-Output '没有找到 LanLink 直连 IP，无需恢复。' }
Write-Output '恢复完成。原有 DHCP/Wi-Fi 配置未被修改。'
`, psQuote(alias))
	return runPowerShell(script)
}

func runElevated(args []string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	quotedArgs := make([]string, 0, len(args))
	for _, arg := range args {
		quotedArgs = append(quotedArgs, psQuote(`"`+strings.ReplaceAll(arg, `"`, `\"`)+`"`))
	}
	script := fmt.Sprintf(
		"$p = Start-Process -FilePath %s -ArgumentList @(%s) -Verb RunAs -Wait -PassThru; exit $p.ExitCode",
		psQuote(exe), strings.Join(quotedArgs, ","),
	)
	return runPowerShell(script)
}

func openFolder(folder string) error {
	cmd := exec.Command("explorer.exe", folder)
	return cmd.Start()
}
