// Package config 解析启动配置（程序目录旁 data/config.json）。
//
// 定位：**只承载「进程启动前必须知道」的参数** —— 监听端口与顺延范围。
// 监听地址刻意不在此列（见 Config 下方说明）。这些值必须在 web.New/Listen
// 之前就确定，无法放进
// 运行期设置存储（cloudprism_settings.json 由 appstate 持有，Web 界面
// 改完要重启才生效，且改不动已经绑好的监听）。其余运行期设置一律仍走
// pkg/settings，不在这里重复。
//
// 容错原则与 pkg/settings.Open 一致：文件不存在 / 损坏 / 字段非法
// 一律回退默认值，**绝不阻塞启动** —— 一个手滑写错的 config.json
// 不该让用户完全打不开程序。回退情况经 Problems 报告给调用方写日志。
package config

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

// 默认值。历史上这些常量硬编码在 main.go，现统一收在这里。
const (
	// DefaultPort 默认监听端口（历史值 7840，保持不变）。
	DefaultPort = 7840
	// DefaultHost 默认主监听地址：恒定仅本机回环。
	// 非回环网卡监听由「网络管理」（network/nic_rules）按网卡动态热启停。
	DefaultHost = "127.0.0.1"
	// DefaultPortRange 默认顺延范围：DefaultPort 起共这么多个端口。
	DefaultPortRange = 10
	// maxPortRange 顺延范围上限，防配置写出一个扫满全端口的离谱值。
	maxPortRange = 256
)

// Config 是启动配置。零值非空时均应先经 Load 填充默认值。
type Config struct {
	// Port 起始监听端口。被占用时向上顺延，见 PortRange。
	Port int
	// PortRange 顺延端口个数（含起始端口），即尝试
	// Port .. Port+PortRange-1。
	PortRange int
	// OpenBrowser 启动后是否自动打开默认浏览器（默认 true；后台挂机可配 false）。
	OpenBrowser bool
	// AllowedHosts 额外放行的 Host 白名单（不含端口或含端口，如自定义域名/MagicDNS）。
	AllowedHosts []string
	// TrustProxyHeaders 是否信任反向代理头（X-Forwarded-For / CF-Connecting-IP / X-Forwarded-Proto），
	// 默认 false，仅在明确经过受信任本机反代时启用。
	TrustProxyHeaders bool
	// RequireAuthForProxy 经过代理头或命中 AllowedHosts 的请求即使来自回环地址，
	// 也强制要求令牌鉴权并按远端执行 localOnlyPaths 拦截。
	// 当配置了 AllowedHosts 且未在 config.json 显式指定 false 时默认开启。
	RequireAuthForProxy bool
}

// Default 返回全默认配置。
func Default() Config {
	return Config{
		Port:        DefaultPort,
		PortRange:   DefaultPortRange,
		OpenBrowser: true,
	}
}

// fileShape 是 config.json 的线上结构。
//
// 用指针接收可选字段，以区分「没写这一项」与「显式写了 0/false」：
// 前者沿用默认值，后者按配置生效或校验回退并记入 Problems。
type fileShape struct {
	Port                *int     `json:"port"`
	PortRange           *int     `json:"port_range"`
	OpenBrowser         *bool    `json:"open_browser"`
	AllowedHosts        []string `json:"allowed_hosts"`
	TrustProxyHeaders   *bool    `json:"trust_proxy_headers"`
	RequireAuthForProxy *bool    `json:"require_auth_for_proxy"`
}

// Load 从 path 载入配置。
//
// 返回的 Config 保证字段全部有效（非法项已回退默认值）；Problems 列出
// 每一条回退原因，供调用方写进启动日志 —— 静默吞掉用户写错的配置会让
// 「我明明配了 8080 怎么还是 7840」无从排查。
//
// path 为空时返回 Default() 与 nil（无配置文件即全默认，不算异常）。
func Load(path string) (Config, []string) {
	cfg := Default()
	if strings.TrimSpace(path) == "" {
		return cfg, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil // 无配置文件是正常情况，静默用默认值
		}
		return cfg, []string{"读取配置文件失败，已用默认值：" + err.Error()}
	}

	// 去掉 UTF-8 BOM：Windows 记事本另存 UTF-8 默认带 BOM，而
	// encoding/json 见到 BOM 会直接报 "invalid character '\ufeff'"。
	// 不剥掉的话，用户用记事本改端口 → 配置静默失效 → 极难自己定位。
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})

	var shape fileShape
	if err := json.Unmarshal(data, &shape); err != nil {
		return cfg, []string{"配置文件不是合法 JSON，已用默认值：" + err.Error()}
	}

	var problems []string
	if shape.Port != nil {
		if p := *shape.Port; p >= 1 && p <= 65535 {
			cfg.Port = p
		} else {
			problems = append(problems, "port 超出 1-65535 范围，已用默认值 "+strconv.Itoa(DefaultPort))
		}
	}
	if shape.PortRange != nil {
		switch r := *shape.PortRange; {
		case r >= 1 && r <= maxPortRange:
			cfg.PortRange = r
		case r > maxPortRange:
			cfg.PortRange = maxPortRange
			problems = append(problems, "port_range 超过上限，已截断为 "+strconv.Itoa(maxPortRange))
		default:
			problems = append(problems, "port_range 过小，已用默认值 "+strconv.Itoa(DefaultPortRange))
		}
	}

	// 端口顺延不能越过 65535，否则 net.Listen 会拿到非法端口。
	if cfg.Port+cfg.PortRange-1 > 65535 {
		room := 65536 - cfg.Port
		if room < 1 {
			room = 1
		}
		cfg.PortRange = room
		problems = append(problems, "port + port_range 越界，已将 port_range 收窄为 "+strconv.Itoa(room))
	}

	if shape.OpenBrowser != nil {
		cfg.OpenBrowser = *shape.OpenBrowser
	}
	if len(shape.AllowedHosts) > 0 {
		seen := map[string]bool{}
		for _, raw := range shape.AllowedHosts {
			h := strings.ToLower(strings.TrimSpace(raw))
			if h == "" || seen[h] {
				continue
			}
			seen[h] = true
			cfg.AllowedHosts = append(cfg.AllowedHosts, h)
		}
	}
	if shape.TrustProxyHeaders != nil {
		cfg.TrustProxyHeaders = *shape.TrustProxyHeaders
	}
	if shape.RequireAuthForProxy != nil {
		cfg.RequireAuthForProxy = *shape.RequireAuthForProxy
	} else if len(cfg.AllowedHosts) > 0 {
		// 配置了反代/穿透白名单但未显式关闭反代鉴权时，默认按安全优先开启强制令牌鉴权，
		// 避免经本机 Caddy/FRP/cloudflared 转发后绕过回环免鉴权与 localOnlyPaths 隔离。
		cfg.RequireAuthForProxy = true
		problems = append(problems, "检测到已配置 allowed_hosts 且未显式设置 require_auth_for_proxy，出于安全默认已启用反代强制鉴权")
	}

	return cfg, problems
}

// Ports 返回按尝试顺序排列的候选端口列表
// （Port, Port+1, ... Port+PortRange-1）。
//
// 实际监听（listenOn）按此顺序顺延；非主实例找出已有实例界面时的探测
// 范围是它的超集（见 main.go mergePorts），两者方向相反、互不构成约束。
func (c Config) Ports() []int {
	n := c.PortRange
	if n < 1 {
		n = 1
	}
	ports := make([]int, 0, n)
	for i := 0; i < n; i++ {
		p := c.Port + i
		if p > 65535 {
			break
		}
		ports = append(ports, p)
	}
	return ports
}
