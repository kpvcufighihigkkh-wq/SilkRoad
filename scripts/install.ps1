# IGH 一键安装脚本（NFR-041）
#
# 用途：把已构建好的 center/edge 二进制与配置文件装进固定目录，并注册为
# Windows 服务。默认只预演（打印将要执行的命令），加 -Execute 才真正改动系统。
#
# 用法（管理员 PowerShell）：
#   .\scripts\install.ps1 -Role center -Binary .\center.exe -Config .\configs\center.yaml -Execute
#   .\scripts\install.ps1 -Role edge   -Binary .\edge-server.exe -Config .\configs\edge.yaml -Execute
#   .\scripts\install.ps1 -Role edge -Action uninstall -Execute
#
# 说明：
#   - 服务由 SCM 直接启动，没有命令行参数，因此配置文件路径通过机器级
#     环境变量 CONFIG_FILE 指定（-NoEnv 可关闭，适合已有统一配置管理时）。
#   - 数据目录（OTA、日志）默认放在安装目录下，可用 -DataDir 覆盖。
#   - 只做「拷贝 + 注册服务 + 设环境变量」；数据库初始化与种子数据由
#     cmd/migrate、cmd/seed 单独执行，不在安装脚本里自动跑。

[CmdletBinding()]
param(
  [Parameter(Mandatory = $true)]
  [ValidateSet('center', 'edge')]
  [string]$Role,

  [ValidateSet('install', 'uninstall', 'status')]
  [string]$Action = 'install',

  # 已构建的二进制路径；默认取仓库根目录下的常见产物名。
  [string]$Binary,

  # 要投放的配置文件；安装时复制为 <InstallDir>\config.yaml。
  [string]$Config,

  [string]$InstallDir,

  # 数据目录；默认 <InstallDir>\data。
  [string]$DataDir,

  # 默认只预演。真正执行会注册/卸载系统服务，必须显式确认。
  [switch]$Execute,

  # 不写机器级 CONFIG_FILE 环境变量。
  [switch]$NoEnv
)

$ErrorActionPreference = 'Stop'

function Fail([string]$message) {
  Write-Host "[错误] $message" -ForegroundColor Red
  exit 1
}

function Resolve-DefaultBinary([string]$role) {
  $candidates = if ($role -eq 'center') {
    @('.\center.exe', '.\center-server.exe', '.\bin\center-server.exe', '.\bin\center.exe')
  } else {
    @('.\edge-server.exe', '.\bin\edge-server.exe', '.\edge.exe')
  }
  foreach ($c in $candidates) {
    if (Test-Path -LiteralPath $c) { return (Resolve-Path -LiteralPath $c).Path }
  }
  return $null
}

if (-not $InstallDir) {
  $InstallDir = Join-Path 'C:\IGH' $Role
}
if (-not $DataDir) {
  $DataDir = Join-Path $InstallDir 'data'
}

$serviceName = if ($Role -eq 'center') { 'igh-center' } else { 'igh-edge' }
$configPath = Join-Path $InstallDir 'config.yaml'

if ($Action -eq 'uninstall' -or $Action -eq 'status') {
  if (-not $Binary) { $Binary = Join-Path $InstallDir (Split-Path -Leaf ($(if ($Role -eq 'center') { 'center.exe' } else { 'edge-server.exe' }))) }
  if (-not (Test-Path -LiteralPath $Binary)) {
    Fail "找不到已安装的二进制：$Binary"
  }
  $svcArgs = @('-service', $Action)
  if ($Execute -and $Action -eq 'uninstall') { $svcArgs += '-service-exec' }
  Write-Host "执行：$Binary $($svcArgs -join ' ')"
  & $Binary @svcArgs
  exit $LASTEXITCODE
}

# ---- install ----
if (-not $Binary) { $Binary = Resolve-DefaultBinary $Role }
if (-not $Binary -or -not (Test-Path -LiteralPath $Binary)) {
  Fail '找不到二进制。请先构建，或用 -Binary 指定路径。'
}
$Binary = (Resolve-Path -LiteralPath $Binary).Path

if ($Config) {
  if (-not (Test-Path -LiteralPath $Config)) { Fail "配置文件不存在：$Config" }
  $Config = (Resolve-Path -LiteralPath $Config).Path
}

$targetBinary = Join-Path $InstallDir (Split-Path -Leaf $Binary)

Write-Host '=== IGH 安装计划 ==='
Write-Host "角色      : $Role"
Write-Host "安装目录  : $InstallDir"
Write-Host "数据目录  : $DataDir"
Write-Host "二进制    : $targetBinary"
Write-Host "配置       : $(if ($Config) { $Config } else { '（未提供，将保留现有 config.yaml）' })"
Write-Host "服务名    : $serviceName"
Write-Host '====================='

if (-not $Execute) {
  Write-Host '当前为预演模式，未做任何改动。确认无误后加 -Execute 重新执行。' -ForegroundColor Yellow
  exit 0
}

New-Item -ItemType Directory -Force -Path $InstallDir, $DataDir | Out-Null

Copy-Item -LiteralPath $Binary -Destination $targetBinary -Force
Write-Host "已复制二进制：$targetBinary"

if ($Config) {
  Copy-Item -LiteralPath $Config -Destination $configPath -Force
  Write-Host "已复制配置：$configPath"
} elseif (-not (Test-Path -LiteralPath $configPath)) {
  $example = Join-Path 'configs' ("{0}.example.yaml" -f $Role)
  if (Test-Path -LiteralPath $example) {
    Copy-Item -LiteralPath $example -Destination $configPath
    Write-Host "未提供 -Config，已用示例配置初始化：$configPath（上线前必须修改）" -ForegroundColor Yellow
  } else {
    Write-Host "未提供配置且找不到示例，服务将只读环境变量启动。" -ForegroundColor Yellow
  }
}

if (-not $NoEnv -and (Test-Path -LiteralPath $configPath)) {
  # 服务没有命令行参数，只能靠机器级环境变量找到配置。
  [Environment]::SetEnvironmentVariable('CONFIG_FILE', $configPath, 'Machine')
  Write-Host "已设置机器级 CONFIG_FILE=$configPath"
}

Write-Host "注册服务：$targetBinary -service install -service-exec"
& $targetBinary -service install -service-exec
if ($LASTEXITCODE -ne 0) { Fail "服务安装失败（退出码 $LASTEXITCODE）" }

Write-Host "服务 $serviceName 已安装。可用 Get-Service $serviceName 查看状态。" -ForegroundColor Green
Write-Host "提示：数据库迁移请运行 cmd/migrate；演示数据请运行 cmd/seed。" -ForegroundColor DarkGray
