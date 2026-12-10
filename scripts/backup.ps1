# IGH 数据库备份（NFR-044）
#
# 用法（可交给 Windows 计划任务，每天执行一次）：
#   .\scripts\backup.ps1
#   .\scripts\backup.ps1 -Role center -CenterDsn "postgres://igh:...@localhost:5433/igh?sslmode=disable"
#
# 数据源默认读机器环境变量（与两个服务一致）：DATABASE_URL / DATABASE_PATH。
# 未配置数据源的一侧自动跳过；任一侧失败时脚本以非零码退出，计划任务可据此告警。

[CmdletBinding()]
param(
  [ValidateSet('all', 'center', 'edge')]
  [string]$Role = 'all',

  # db-backup 可执行文件路径。
  [string]$Binary = '.\db-backup.exe',

  [string]$BackupDir = 'C:\IGH\backups',

  # 保留天数；<=0 表示不清理。
  [int]$KeepDays = 30,

  [string]$CenterDsn = $env:DATABASE_URL,
  [string]$EdgeDb = $env:DATABASE_PATH
)

$ErrorActionPreference = 'Stop'

if (-not (Test-Path -LiteralPath $Binary)) {
  Write-Host "[错误] 找不到 $Binary，请先构建 cmd/db-backup 或指定 -Binary" -ForegroundColor Red
  exit 1
}

$failed = $false

function Invoke-Backup([string]$kind, [string]$source) {
  if (-not $source) {
    Write-Host "跳过 $kind：未配置数据源" -ForegroundColor Yellow
    return $true
  }
  Write-Host "== $kind 备份 ==" -ForegroundColor Cyan
  & $Binary -role $kind -source $source -dir $BackupDir -keep-days $KeepDays
  return ($LASTEXITCODE -eq 0)
}

if ($Role -eq 'all' -or $Role -eq 'center') {
  if (-not (Invoke-Backup 'center' $CenterDsn)) { $failed = $true }
}
if ($Role -eq 'all' -or $Role -eq 'edge') {
  if (-not (Invoke-Backup 'edge' $EdgeDb)) { $failed = $true }
}

if ($failed) {
  Write-Host "备份存在失败项，请检查上方输出" -ForegroundColor Red
  exit 1
}
Write-Host "全部备份完成" -ForegroundColor Green
