// CloudPrism Go 版入口（v33 起 Web 服务模式为唯一形态）。
//
// 架构：HTTP server（API+SSE+静态前端+代理流）+ 系统托盘守护进程。
// 业务逻辑（internal/appstate + internal/bind + pkg/*）完全复用，不依赖 Wails。
// 前端 Vue 组件逻辑复用，数据层改 fetch/SSE（不依赖 wailsjs runtime）。
//
// 启动顺序：依赖图 → 读 data/config.json（起始端口/地址/顺延范围）→
// 内嵌前端 dist → 主监听恒绑 127.0.0.1 + 端口顺延 + 单实例探测 →
// 启动动态多网卡/多端口管理（按白名单规则热启停如 WireGuard:80 等监听器）→
// 开浏览器 → Serve（goroutine）→ 托盘消息循环（主线程）。
// 退出：托盘「退出」/ NavRail「退出」/ SIGINT → 统一收尾（停帧循环→
// Shutdown→ 锁库 → 关日志 → 移除托盘）。
package main

import (
	"context"
	"embed"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/platform/win"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/tray"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/internal/web"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/config"
	"github.com/Sagiri-lzumi/cloudprism/windowsgo/pkg/paths"
)

// assets 内嵌前端产物。Web 模式下 HTTP server 直接 serve 这份 dist。
//
//go:embed all:frontend/dist
var assets embed.FS

// 监听端口不再硬编码：起始端口与顺延范围来自程序目录旁的
// data/config.json（见 pkg/config），缺省值等价于历史的 7840 + 顺延 10。
// 单实例与否由数据目录上的命名互斥体决定（win.AcquireInstanceLock），
// 与端口无关 —— 端口扫描只用于非主实例找出已有实例的界面地址。

func main() {
	// 启动配置（data/config.json）：起始端口与顺延范围。
	// 先于一切副作用读取（Load 是纯函数，不碰日志/设置），因为单实例闸门
	// 需要它与默认端口段一起构成探测范围。
	// 缺失或损坏一律回退默认值；每条回退都写进日志，不让用户写错的配置
	// 静默失效（否则「我明明配了 8080 怎么还是 7840」无从排查）。
	launchCfg, cfgProblems := config.Load(paths.LaunchConfigFile())
	ports := launchCfg.Ports()

	// 单实例闸门必须在 NewApp() **之前**：NewApp 会打开 data/logs 下的日志
	// 文件并初始化设置存储，两个进程同时持有这些文件会互相踩踏
	//（loggingx 轮转要 os.Remove + os.Rename 整条链，另一方正在写的文件
	// 可能被删掉；设置存储是「最后写入者胜」，会静默丢改动）。
	//
	// 这里锁的是**数据目录**而不是端口：真正的约束是「一个数据目录只能有
	// 一个进程」。端口扫描只是它的一个代理指标，且自端口可配之后不再可靠
	// —— 改了 config.json 的 port 重启，新进程扫的是新端口段，探测不到
	// 仍在旧端口上运行的实例，于是两个进程共享同一个 data/。
	//
	// 锁建立失败（环境异常）时 fail-open 照常启动：单实例约束不该让用户
	// 完全打不开程序。
	if primary, lockErr := win.AcquireInstanceLock(paths.DataDir()); lockErr != nil {
		log.Printf("[warn] 单实例锁不可用，跳过单实例检查: %v", lockErr)
	} else if !primary {
		// 已有实例在跑。端口可配后无法确定它用的是哪一段配置，故默认段与
		// 当前配置段都扫一遍；找到就把它的界面打开，找不到则明确告知。
		if url := detectRunningInstance(mergePorts(config.Default().Ports(), ports)); url != "" {
			_ = win.OpenURL(url)
		} else {
			win.FatalMessage("CloudPrism 已在运行",
				"检测到本程序已在运行（同一数据目录只允许一个实例）。\n\n"+
					"请使用已打开的程序界面；若确实需要启动新实例，请先从托盘退出旧实例。")
		}
		return
	}

	app := NewApp()
	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	app.holder.Set(rootCtx)
	for _, p := range cfgProblems {
		app.log.Warn("启动配置回退", "problem", p, "file", paths.LaunchConfigFile())
	}

	// 内嵌前端 dist → fs.Sub 取 frontend/dist 子树，注入 web.Server。
	dist, err := fs.Sub(assets, "frontend/dist")
	if err != nil {
		fatal("CloudPrism 启动失败", "内嵌前端 dist 失败: "+err.Error())
	}

	// Web server：API + SSE + 静态前端 + 代理流 + 动态多网卡管理。
	srv := web.New(app.log, app.st, app.holder, app.vault, app.files,
		app.transfer, app.settings, app.preview, app.localfs, app.lan, dist)
	srv.SetVersionFn(app.Version)
	srv.SetConfiguredPort(launchCfg.Port)
	srv.ConfigureProxy(launchCfg.AllowedHosts, launchCfg.TrustProxyHeaders, launchCfg.RequireAuthForProxy)

	// 主监听器恒绑 127.0.0.1（保证本机永不被锁在门外）；其余允许访问的网卡
	// （如 WireGuard 绑 80 端口）由 netManager 按白名单规则独立绑定并动态热刷新。
	if app.st.Store().Int("listen/lan", 0) == 1 && len(app.lan.Rules()) == 0 {
		app.log.Warn("旧版全局局域网档（listen/lan）已退役，请在「网络管理」页为需要放行的网卡开启监听")
	}

	// 端口从配置的起始端口起顺延，直到找到一个可绑端口。
	port, err := listenOn(srv, config.DefaultHost, "", ports)
	if err != nil {
		fatal("CloudPrism Web 服务启动失败", err.Error())
	}
	// 启动动态多网卡/多端口管理（按已保存规则拉起如 WireGuard:80 等监听器，并每 5 秒热对账）
	srv.StartNetworkManager()

	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	app.log.Info("CloudPrism Web 就绪", "url", url,
		"netBindings", srv.NetworkActiveCount(), "frontend", frontendFingerprint())

	// 打开默认浏览器到 Web 界面（支持 config.json open_browser:false 后台静默挂机）。
	if os.Getenv("CP_NO_BROWSER") == "1" || !launchCfg.OpenBrowser {
		app.log.Info("静默启动：不自动打开浏览器", "url", url)
	} else if err := win.OpenURL(url); err != nil {
		app.log.Warn("打开浏览器失败，请手动访问", "url", url, "err", err)
	}

	// goroutine 里开始服务（阻塞直到 Shutdown）。
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				app.log.Error("Web 服务协程异常恢复", "panic", rec)
			}
		}()
		if err := srv.Serve(); err != nil && err != http.ErrServerClosed {
			app.log.Error("Web 服务异常退出", "err", err)
		}
	}()

	// 定时刷新系统托盘悬停提示（显示连接状态与活跃传输任务数）。
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				app.log.Error("托盘状态刷新协程异常恢复", "panic", rec)
			}
		}()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		lastTip := ""
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-t.C:
				snap := app.st.Snapshot()
				tip := "CloudPrism · 未连接"
				if snap.Connected {
					if snap.TransferActive && snap.TransferTasks > 0 {
						tip = fmt.Sprintf("CloudPrism · %s（%d 项传输中）", snap.VaultName, snap.TransferTasks)
					} else {
						tip = "CloudPrism · 已连接：" + snap.VaultName
					}
				}
				if tip != lastTip {
					lastTip = tip
					tray.SetTooltip(tip)
				}
			}
		}
	}()

	// 统一退出信号：托盘「退出」/ /api/app/quit / SIGINT。
	quitCh := make(chan struct{}, 1)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	// 后端触发退出（/api/app/quit）与 SIGINT：tray.Run 占主 goroutine，
	// 无法直接 select srv.QuitCh()/sigCh，故用 goroutine 监听并：
	//   1) 调 tray.Quit() 让托盘消息循环结束（tray.Run 返回，主 goroutine 释放）；
	//   2) 经 quitCh 通知主流程继续优雅收尾。
	go func() {
		select {
		case <-srv.QuitCh():
		case <-sigCh:
		}
		tray.Quit()
		select {
		case quitCh <- struct{}{}:
		default:
		}
	}()

	// 托盘占主 goroutine（Windows 消息循环要求）；HTTP server 已在 goroutine。
	// 若仍有在途传输/删除任务，点击托盘「退出」前弹出确认框防止误退出。
	tray.RunWithConfirm(
		func() { _ = win.OpenURL(url) }, // 打开界面
		func() { app.st.LockVault() },   // 锁定密库
		func() bool {
			if !app.st.Queue().HasActive() {
				return true
			}
			return win.ConfirmMessage(
				"确认退出 CloudPrism",
				"当前仍有传输或删除任务正在进行中，立即退出将中断这些任务。\n\n确定要退出吗？",
			)
		},
		// 退出：托盘消息循环已由 tray 包结束，这里只通知主流程收尾。
		func() {
			select {
			case quitCh <- struct{}{}:
			default:
			}
		},
	)

	// 主流程阻塞在 quitCh：托盘「退出」/ /api/app/quit / SIGINT 三路任一触发。
	<-quitCh

	// 优雅收尾：先取消根 ctx（立即中断导出/长连接请求）→ 停 HTTP → 锁库等待 worker 退出 → 关日志 → 移除托盘。
	app.log.Info("CloudPrism 退出中")
	rootCancel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	app.st.LockVault()
	tray.Quit()
	app.log.Info("CloudPrism 退出")
	app.closeLog()
}

// mergePorts 合并两组端口并去重，保持各组内部顺序（先 a 后 b）。
//
// 用途：单实例探测无法预知「已在运行的那个实例」用的是哪份配置，故把
// 默认端口段与当前配置段一起探测，避免改了 port 之后互相看不见。
func mergePorts(a, b []int) []int {
	seen := make(map[int]bool, len(a)+len(b))
	out := make([]int, 0, len(a)+len(b))
	for _, group := range [][]int{a, b} {
		for _, p := range group {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// detectRunningInstance 在候选端口上找出**已在运行的实例的界面地址**：
// POST /api/app/ping（500ms 超时，body 带 token=probe），应答 pong:probe
// 即认作本程序。返回其 URL；无则空串。
//
// 调用时机只有一处：非主实例（数据目录锁已被持有）想把已有实例的界面打开。
// 它探测的是「默认端口段 ∪ 当前配置段」——无法预知在跑的实例用的是哪份
// 配置，两段都要扫。能否启动新实例不由本函数决定（那是命名互斥体的职责），
// 所以探测范围不需要与 listenOn 的列表有任何关系。
//
// 用 POST 而非 GET：/api/* 一律只接受 POST（见 web.apiMethodOK）。
func detectRunningInstance(ports []int) string {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	for _, p := range ports {
		resp, err := client.Post(
			fmt.Sprintf("http://127.0.0.1:%d/api/app/ping", p),
			"application/json",
			strings.NewReader(`{"Token":"probe"}`),
		)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(body), "pong:probe") {
			return fmt.Sprintf("http://127.0.0.1:%d", p)
		}
	}
	return ""
}

// listenOn 按 ports 顺序尝试绑 host（恒为 127.0.0.1），范围与单实例探测一致；
// token 透传给访问闸门（空串 = 纯本机 fail-closed 模式）。返回实际监听端口。
func listenOn(srv *web.Server, host string, token string, ports []int) (int, error) {
	for _, p := range ports {
		addr, err := srv.Listen(host, p, token)
		if err != nil {
			continue // 端口被占（单实例已由数据目录锁排除本程序），顺延
		}
		// addr 形如 127.0.0.1:7840；解析出实际端口。
		_, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return p, nil
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return p, nil
		}
		return port, nil
	}
	return 0, fmt.Errorf("无可绑端口（尝试 %v 均失败），可在 %s 里改 port / port_range",
		ports, paths.LaunchConfigFile())
}

// fatal 报告致命错误并终止进程。
func fatal(title, text string) {
	log.Printf("[fatal] %s: %s", title, text)
	win.FatalMessage(title, text)
	os.Exit(1)
}

// frontendFingerprint 定义在 app.go（启动日志核对前端版本用）。
