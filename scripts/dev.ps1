# CloudPrism dev script: build the backend, stream backend/frontend logs side by side.
#   [backend]  green  - Go HTTP server (stdout/stderr + .devdata/logs/cloudprism.log)
#   [frontend] yellow - Vite dev server (HMR)
# Backend changes: rerun this script. Frontend changes: Vite HMR. Ctrl+C stops all.
#
# 首次运行（或 dist 被清掉后）：脚本会先跑一次前端构建生成 frontend\dist。
# dist 是纯构建产物、不入库，而 //go:embed all:frontend/dist 要求目录存在，
# 缺了它 go build 直接失败——见下面 [2/5] 的说明。
$ErrorActionPreference = 'Stop'

$ROOT          = Split-Path $PSScriptRoot -Parent
$BACKEND_DIR   = Join-Path $ROOT 'WindowsGo'
$FRONTEND_DIR  = Join-Path $BACKEND_DIR 'frontend'
$BACKEND_EXE   = 'CloudPrismGo-dev.exe'
$BACKEND_PROC  = [System.IO.Path]::GetFileNameWithoutExtension($BACKEND_EXE)
$BACKEND_PORT  = 7840
$FRONTEND_PORT = 5173

# Log tags (single definition, reused everywhere).
$TAG_DEV = '[dev]'
$TAG_BE  = '[backend]'
$TAG_FE  = '[frontend]'

# 共享辅助函数（Remove-Tree / Stop-RepoProcess / Stop-RepoPortListeners）：
# 单一实现，见 scripts\lib\CloudPrism.ps1。
. (Join-Path $PSScriptRoot "lib\CloudPrism.ps1")

# Stop-DevPortListeners: free the dev ports, but ONLY kill processes whose command
# line references this repo - never touch an unrelated app that happens to share a port.
function Stop-DevPortListeners {
    # 后端可能顺延（BACKEND_ACTUAL_PORT 在探测后才有值），清扫要带上实际端口
    $ports = @($BACKEND_PORT, $FRONTEND_PORT)
    if (Get-Variable BACKEND_ACTUAL_PORT -ErrorAction SilentlyContinue) { $ports += $BACKEND_ACTUAL_PORT }
    [void](Stop-RepoPortListeners -ports $ports -repoRoot $ROOT)
}

# ---- [1/5] 结束旧后端 ----
Write-Host "$TAG_DEV [1/5] stopping old backend..." -ForegroundColor Cyan
[void](Stop-RepoProcess -processName $BACKEND_PROC -repoRoot $ROOT)
# 与 run.ps1 共用 WindowsGo\.devdata，顺带清理本仓库遗留的 CloudPrismRun 进程
[void](Stop-RepoProcess -processName 'CloudPrismRun' -repoRoot $ROOT)
# also free the dev ports: a crashed previous run may leave vite/node holding them
Stop-DevPortListeners

# ---- [2/5] 前端依赖 + 内嵌产物 dist ----
# main.go 用 //go:embed all:frontend/dist 吃这份产物，而 dist 是纯构建产物、
# **不入库**（见根 .gitignore 的说明）。fresh clone / 清过 dist 之后它不存在，
# go build 会直接报 "pattern all:frontend/dist: no matching files"，与前端代码
# 无关，只是编译前提没备好。
#
# 这里刻意跑真实的 npm run build，而不是塞一个占位 index.html：占位会被 embed
# 进 exe（开发态虽由 Vite 提供界面，但 7840 端口仍会 serve 出这个假页面），并且
# 会让 build.ps1 的 S1 自检（拿 dist/index.html 里的产物名核对 exe）失去意义。
#
# 依赖安装也一并放在这里（原在启动 Vite 之前）：dist 构建与 Vite dev 共用同一份
# node_modules，装一次即可；且此时后端尚未启动，失败直接退出无需清理进程。
Push-Location $FRONTEND_DIR
try {
    if (-not (Test-Path 'node_modules')) {
        Write-Host "$TAG_DEV [2/5] first run: npm install..." -ForegroundColor Cyan
        npm install
        if ($LASTEXITCODE -ne 0) { Write-Host "$TAG_DEV npm install failed." -ForegroundColor Red; exit 1 }
    }
    if (-not (Test-Path 'dist\index.html')) {
        Write-Host "$TAG_DEV [2/5] frontend dist missing (build artifact, not in git): npm run build..." -ForegroundColor Cyan
        npm run build
        if ($LASTEXITCODE -ne 0) { Write-Host "$TAG_DEV npm run build failed." -ForegroundColor Red; exit 1 }
    }
} finally { Pop-Location }

# ---- [3/5] 编译后端 ----
Write-Host "$TAG_DEV [3/5] building backend..." -ForegroundColor Cyan
Push-Location $BACKEND_DIR
try {
    New-Item -ItemType Directory -Force 'build\bin' | Out-Null
    $env:CGO_ENABLED = '0'
    go build -trimpath -o "build\bin\$BACKEND_EXE" .
    if ($LASTEXITCODE -ne 0) { Write-Host "$TAG_DEV backend build failed." -ForegroundColor Red; exit 1 }
} finally { Pop-Location }

# ---- 日志文件准备（后端启动前建好，避免丢早期日志） ----
$env:CLOUDPRISM_DATA_DIR = Join-Path $BACKEND_DIR '.devdata'   # 开发态数据目录固定，不随 exe 路径漂移
$logDir = Join-Path $env:CLOUDPRISM_DATA_DIR 'logs'
New-Item -ItemType Directory -Force $logDir | Out-Null
$beLog = Join-Path $logDir 'cloudprism.log'
$beOut = Join-Path $logDir 'dev-be-out.log'
$beErr = Join-Path $logDir 'dev-be-err.log'
$feOut = Join-Path $logDir 'dev-fe-out.log'
$feErr = Join-Path $logDir 'dev-fe-err.log'
# Truncate dev logs; a leftover process may still hold a lock - tolerate that and
# tail such files from their current end instead of dying (ErrorActionPreference=Stop).
$cleared = @{}
foreach ($f in @($beOut, $beErr, $feOut, $feErr)) {
    try { '' | Set-Content -Encoding ascii -LiteralPath $f; $cleared[$f] = $true }
    catch { $cleared[$f] = $false; Write-Host "$TAG_DEV warn: log file locked, tailing from end: $f" -ForegroundColor DarkYellow }
}
if (-not (Test-Path $beLog)) { New-Item -ItemType File $beLog | Out-Null }
$beLogLen = (Get-Item $beLog).Length   # 只尾随新日志，不刷历史

# ---- [3/4] 启动后端 ----
# 端口预检（先判归属，再定动作）：目标端口被占用时——
#   是本仓库跑起来的（按进程路径/命令行判定，见 lib 的 Resolve-PortOwner）
#     → 停掉它，再起新的；
#   不是本项目的 → 报错退出，绝不静默顺延到一个你没预期的端口。
$intendedPort = $BACKEND_PORT
$devCfg = Join-Path $env:CLOUDPRISM_DATA_DIR 'config.json'
if (Test-Path $devCfg) {
    try {
        $c = Get-Content $devCfg -Raw -Encoding UTF8 | ConvertFrom-Json
        if ($c.port -and $c.port -ge 1 -and $c.port -le 65535) { $intendedPort = [int]$c.port }
    } catch { }
}
$owner = Resolve-PortOwner -port $intendedPort -repoRoot $ROOT
if ($owner.State -eq "Foreign") {
    Write-Host "$TAG_DEV port $intendedPort is held by $($owner.Name) (pid $($owner.ProcessId)), not a CloudPrism process from this repo." -ForegroundColor Red
    Write-Host "$TAG_DEV free the port yourself, or change port in WindowsGo\.devdata\config.json" -ForegroundColor Red
    exit 1
}
if ($owner.State -eq "Ours") {
    Write-Host "$TAG_DEV port $intendedPort held by our leftover $($owner.Name) (pid $($owner.ProcessId)); stopping it" -ForegroundColor DarkYellow
    Stop-Process -Id $owner.ProcessId -Force -ErrorAction SilentlyContinue
    Start-Sleep -Milliseconds 500
}

Write-Host "$TAG_DEV [4/5] starting backend (config port, falls forward from $BACKEND_PORT)..." -ForegroundColor Cyan
$env:CP_NO_BROWSER = '1'
$env:CP_DEV_ORIGIN = "http://127.0.0.1:$FRONTEND_PORT"
$beCmd = "`"$BACKEND_DIR\build\bin\$BACKEND_EXE`" > `"$beOut`" 2> `"$beErr`""
$bePsi = New-Object System.Diagnostics.ProcessStartInfo
$bePsi.FileName = 'cmd.exe'
$bePsi.Arguments = '/d /c "' + $beCmd + '"'
$bePsi.WorkingDirectory = $BACKEND_DIR
$bePsi.UseShellExecute = $false
$bePsi.CreateNoWindow = $true
$beProc = [System.Diagnostics.Process]::Start($bePsi)

# 后端实际端口不猜、不扫：web.Server.Listen 成功后会往自己的日志写
# 「Web 服务启动 addr=127.0.0.1:<port>」。读本进程自己的日志是权威来源——
# 端口扫描分不清「本次启动的这个」和「别的 CloudPrism 实例」（曾把 vite
# 代理到别的实例；后来加的快照又会在旧实例死得慢时误报没起来），而日志
# 只会写本进程实际绑定的端口。
#
# 只读 $beLogLen 之后的内容：cloudprism.log 是追加写的、带历史，且中文行是
# 多字节，必须按字节偏移读（dev.ps1 在后端启动前已记录其长度）。
$BACKEND_ACTUAL_PORT = 0
$deadline = (Get-Date).AddSeconds(15)
while ((Get-Date) -lt $deadline) {
    try {
        $fs = [System.IO.File]::Open($beLog, 'Open', 'Read', 'ReadWrite')
        try {
            if ($fs.Length -gt $beLogLen) {
                $fs.Position = $beLogLen
                $buf = New-Object byte[] ($fs.Length - $beLogLen)
                [void]$fs.Read($buf, 0, $buf.Length)
                $tail = [System.Text.Encoding]::UTF8.GetString($buf)
                # 仅匹配主回环监听日志，防止网络管理动态开启 WireGuard:80 后被后续 addr=10.x.x.x:80 误覆盖
                $m = [regex]::Matches($tail, 'Web 服务启动[^\r\n]*addr=127\.0\.0\.1:([0-9]+)')
                if ($m.Count -gt 0) { $BACKEND_ACTUAL_PORT = [int]$m[$m.Count - 1].Groups[1].Value }
            }
        } finally { $fs.Dispose() }
    } catch { }
    if ($BACKEND_ACTUAL_PORT -gt 0) { break }
    Start-Sleep -Milliseconds 400
}
if ($BACKEND_ACTUAL_PORT -eq 0) {
    # 预检已清掉同数据目录的旧实例，走到这里仍没写日志，多半是实例锁还没随
    # 旧进程咽气而释放（内核回收有几毫秒到几百毫秒延迟），重跑一次即可。
    Write-Host "$TAG_DEV backend did not report its port within 15s; see $beErr" -ForegroundColor Red
    Write-Host "$TAG_DEV if a previous run was just stopped, re-run once (the single-instance lock may still be releasing)." -ForegroundColor DarkYellow
    [void](Stop-RepoProcess -processName $BACKEND_PROC -repoRoot $ROOT)
    exit 1
}
Write-Host "$TAG_DEV backend listening on 127.0.0.1:$BACKEND_ACTUAL_PORT" -ForegroundColor Cyan
# vite.config.ts 读 CP_BACKEND_ORIGIN 决定代理目标；在启动前端前注入，
# ProcessStartInfo(UseShellExecute=false) 默认继承本进程环境。
$env:CP_BACKEND_ORIGIN = "http://127.0.0.1:$BACKEND_ACTUAL_PORT"

# ---- [5/5] 启动 Vite ----
# 依赖与 dist 已在 [2/5] 备好，这里只负责拉起 dev server。
Write-Host "$TAG_DEV [5/5] starting frontend (http://127.0.0.1:$FRONTEND_PORT)..." -ForegroundColor Cyan
$feCmd = "npm run dev -- --host 127.0.0.1 --port $FRONTEND_PORT --strictPort > `"$feOut`" 2> `"$feErr`""
$fePsi = New-Object System.Diagnostics.ProcessStartInfo
$fePsi.FileName = 'cmd.exe'
$fePsi.Arguments = '/d /c "' + $feCmd + '"'
$fePsi.WorkingDirectory = $FRONTEND_DIR
$fePsi.UseShellExecute = $false
$fePsi.CreateNoWindow = $true
$feProc = [System.Diagnostics.Process]::Start($fePsi)

# ---- 活性探测：以端口监听为准（进程句柄在部分环境下不可靠） ----
function Test-PortListen([int]$port) {
    # 用裸 TCP 连接探测：Get-NetTCPConnection 在部分受限环境里查不到本机监听
    try {
        $c = New-Object System.Net.Sockets.TcpClient
        $iar = $c.BeginConnect('127.0.0.1', $port, $null, $null)
        $ok = $iar.AsyncWaitHandle.WaitOne(400)
        if ($ok) { $c.EndConnect($iar) }
        $c.Close()
        return $ok
    } catch { return $false }
}

# ---- 尾随输出：逐源增量读取，加前缀 + 颜色 ----
# Start position per file: 0 when truncated just now, else current end (skip stale content).
function Get-StartPos($path) { if ($cleared[$path]) { 0L } else { (Get-Item $path).Length } }
$script:opened = $false
$sources = @(
    @{ Path = $beOut; Tag = $TAG_BE; Color = 'Green';      Pos = (Get-StartPos $beOut); Leftover = '' },
    @{ Path = $beErr; Tag = $TAG_BE; Color = 'DarkGreen';  Pos = (Get-StartPos $beErr); Leftover = '' },
    @{ Path = $beLog; Tag = $TAG_BE; Color = 'Green';      Pos = $beLogLen;             Leftover = '' },
    @{ Path = $feOut; Tag = $TAG_FE; Color = 'Yellow';     Pos = (Get-StartPos $feOut); Leftover = '' },
    @{ Path = $feErr; Tag = $TAG_FE; Color = 'DarkYellow'; Pos = (Get-StartPos $feErr); Leftover = '' }
)

function Read-NewLines([hashtable]$s) {
    if (-not (Test-Path $s.Path)) { return }
    $read = 0; $buf = $null
    try {
        $fs = [System.IO.File]::Open($s.Path, 'Open', 'Read', 'ReadWrite')
        try {
            if ($fs.Length -lt $s.Pos) { $s.Pos = 0 }   # 日志轮转后文件变小，从头读
            $len = $fs.Length - $s.Pos
            if ($len -le 0) { return }
            $buf = New-Object byte[] $len
            $fs.Position = $s.Pos
            $read = $fs.Read($buf, 0, $len)
            $s.Pos += $read
        } finally { $fs.Dispose() }
    } catch { return }
    if ($read -le 0) { return }
    $text = $s.Leftover + [System.Text.Encoding]::UTF8.GetString($buf, 0, $read)
    $nl = $text.EndsWith([char]10)
    $lines = [regex]::Split($text, '\r?\n')
    if ($nl) {
        $s.Leftover = ''
    } else {
        if ($lines.Count -eq 1) { $s.Leftover = $lines[0]; $lines = @() }
        else { $s.Leftover = $lines[-1]; $lines = $lines[0..($lines.Count - 2)] }
    }
    foreach ($l in $lines) {
        $l = ($l -replace "\x1b\[[0-9;]*[A-Za-z]", '').TrimEnd()
        if ($l -eq '') { continue }
        # npm noise: legacy .npmrc keys warning + run banner, pure clutter
        if ($l -match '^npm (warn|notice)') { continue }
        Write-Host "$($s.Tag)" -NoNewline -ForegroundColor $s.Color
        Write-Host " $l"
        if (-not $script:opened -and $l -match 'Local:') {
            $script:opened = $true
            Start-Process "http://127.0.0.1:$FRONTEND_PORT"
        }
    }
}

Write-Host ''
Write-Host "$TAG_DEV ready: green=$TAG_BE  yellow=$TAG_FE  Ctrl+C to stop all." -ForegroundColor Cyan
$beWarned = $false; $feWarned = $false
$started = Get-Date
try {
    while ($true) {
        foreach ($s in $sources) { Read-NewLines $s }
        $elapsed = ((Get-Date) - $started).TotalSeconds
        if (-not $beWarned -and $elapsed -gt 10 -and -not (Test-PortListen $BACKEND_ACTUAL_PORT)) {
            $beWarned = $true
            Write-Host "$TAG_BE port not listening, process may have exited." -ForegroundColor Red
        }
        if (-not $feWarned -and $elapsed -gt 15 -and -not (Test-PortListen $FRONTEND_PORT)) {
            $feWarned = $true
            Write-Host "$TAG_FE port not listening, process may have exited." -ForegroundColor Red
        }
        # either side exits -> stop everything (finally block kills the rest)
        if ($beWarned -or $feWarned) {
            foreach ($s in $sources) { Read-NewLines $s }
            Write-Host "$TAG_DEV a process exited, stopping the rest..." -ForegroundColor Red
            break
        }
        Start-Sleep -Milliseconds 300
    }
} finally {
    Write-Host "$TAG_DEV stopping all processes..." -ForegroundColor Cyan
    [void](Stop-RepoProcess -processName $BACKEND_PROC -repoRoot $ROOT)
    foreach ($p in @($beProc, $feProc)) {
        if ($p) { cmd /c "taskkill /T /F /PID $($p.Id) >nul 2>&1" }
    }
    # last resort: kill whatever still listens on the dev ports (catches orphaned
    # vite/node trees that taskkill /T sometimes misses)
    Stop-DevPortListeners
}
