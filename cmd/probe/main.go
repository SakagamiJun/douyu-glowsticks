package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SakagamiJun/douyu-glowsticks/internal/config"
	"github.com/SakagamiJun/douyu-glowsticks/internal/douyu"

	http "github.com/bogdanfinn/fhttp"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
)

type JWTHeader struct {
	Typ string `json:"typ"`
	Alg string `json:"alg"`
}

type JWTPayload struct {
	UID   int64    `json:"uid"`
	Ct    int      `json:"ct"`
	Sub   string   `json:"sub"`
	Aud   []string `json:"aud"`
	Biz   int      `json:"biz"`
	LtkID int64    `json:"ltkid"`
	Stk   string   `json:"stk"`
	Exp   int64    `json:"exp"`
	Iat   int64    `json:"iat"`
	Key   string   `json:"key"`
}

func parseJWT(tokenStr string) (*JWTPayload, error) {
	parts := strings.Split(tokenStr, ".")
	if len(parts) < 2 {
		return nil, fmt.Errorf("jwt format invalid, parts count: %d", len(parts))
	}
	payloadB64 := parts[1]
	padded := payloadB64 + strings.Repeat("=", (4-len(payloadB64)%4)%4)
	data, err := base64.URLEncoding.DecodeString(padded)
	if err != nil {
		data, err = base64.RawURLEncoding.DecodeString(payloadB64)
		if err != nil {
			return nil, fmt.Errorf("failed to decode b64: %w", err)
		}
	}
	var payload JWTPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("failed to unmarshal payload json: %w", err)
	}
	return &payload, nil
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		return
	}

	command := os.Args[1]
	switch command {
	case "inspect":
		runInspect(os.Args[2:])
	case "traffic":
		runTraffic(os.Args[2:])
	case "api":
		runAPI(os.Args[2:])
	case "login":
		runLogin(os.Args[2:])
	case "refresh":
		runRefresh(os.Args[2:])
	default:
		fmt.Printf("未知命令: %s\n", command)
		printUsage()
	}
}

func printUsage() {
	fmt.Println(`斗鱼登录凭证实测与分析探针工具 (Douyu Probe)

用法:
  go run ./cmd/probe <command> [arguments]

支持命令:
  inspect   分析当前凭据中所有 Cookie 的类型、生命周期及 JWT 签发/过期时刻，并测试线上接口有效性
  traffic   在无头/可视化浏览器中监控页面加载时的全量网络请求与 Set-Cookie 响应，严谨断言是否有核心 Token 刷新
  api       直接探测 Passport 与核心会话接口，观测是否有主动刷新逻辑
  login     支持持久化 Profile (UserDataDir) 的登录与凭证提取实验
  refresh   实测 LTP0 + safeAuth 官方换票机制，验证能否无感换取全新 7 天凭证

示例:
  go run ./cmd/probe inspect -config config.json
  go run ./cmd/probe traffic -config config.json -url https://www.douyu.com/1
  go run ./cmd/probe traffic -config config.json -url https://www.douyu.com/member/cp
  go run ./cmd/probe api -config config.json
  go run ./cmd/probe login -persist -profile-dir ./data/chrome_profile
  go run ./cmd/probe refresh -config config.json -ltp0 <LTP0值>`)
}

// ==========================================
// 1. inspect 命令
// ==========================================

func runInspect(args []string) {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	configPath := fs.String("config", "config.json", "配置文件路径")
	fs.Parse(args)

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Printf("加载配置文件失败: %v\n", err)
		return
	}

	fmt.Printf("=========================================================================\n")
	fmt.Printf("               斗鱼凭证深入剖析报告 (文件: %s)\n", *configPath)
	fmt.Printf("=========================================================================\n\n")

	var coreAuthCookies []config.Cookie
	var sessionCookies []config.Cookie
	var analyticsCookies []config.Cookie
	var otherCookies []config.Cookie

	now := time.Now()

	for _, c := range cfg.Cookies {
		name := c.Name
		if isCoreAuthCookie(name) {
			coreAuthCookies = append(coreAuthCookies, c)
		} else if isSessionCookie(name) {
			sessionCookies = append(sessionCookies, c)
		} else if isAnalyticsCookie(name) {
			analyticsCookies = append(analyticsCookies, c)
		} else {
			otherCookies = append(otherCookies, c)
		}
	}

	fmt.Printf("1. 核心鉴权凭据 (Core Auth Tokens) - 共 %d 项:\n", len(coreAuthCookies))
	fmt.Printf("-------------------------------------------------------------------------\n")
	for _, c := range coreAuthCookies {
		expStr := "SESSION"
		ttlStr := "-"
		if c.Expires > 0 {
			expTime := time.Unix(c.Expires, 0)
			expStr = expTime.Format("2006-01-02 15:04:05")
			if expTime.Before(now) {
				ttlStr = fmt.Sprintf("已过期 %v", now.Sub(expTime).Round(time.Second))
			} else {
				ttlStr = fmt.Sprintf("剩余 %v", expTime.Sub(now).Round(time.Second))
			}
		}
		valSnippet := c.Value
		if len(valSnippet) > 24 {
			valSnippet = valSnippet[:10] + "..." + valSnippet[len(valSnippet)-8:]
		}
		fmt.Printf("  • %-22s domain=%-16s expires=%-19s (%s) val=%s\n",
			c.Name, c.Domain, expStr, ttlStr, valSnippet)

		if strings.Contains(c.Name, "jwt") {
			payload, err := parseJWT(c.Value)
			if err == nil {
				iatT := time.Unix(payload.Iat, 0)
				expT := time.Unix(payload.Exp, 0)
				duration := expT.Sub(iatT)
				fmt.Printf("    └─ [JWT明文解密] uid=%d, ltkid=%d, sub=%s, stk=%s\n",
					payload.UID, payload.LtkID, payload.Sub, payload.Stk)
				fmt.Printf("       签发时间 iat: %s, 到期时间 exp: %s, 总有效时长: %v (%.2f 天)\n",
					iatT.Format("2006-01-02 15:04:05"), expT.Format("2006-01-02 15:04:05"),
					duration, duration.Hours()/24.0)
				if expT.Before(now) {
					fmt.Printf("       状态: [已过期] 已超时 %v\n", now.Sub(expT).Round(time.Second))
				} else {
					fmt.Printf("       状态: [有效] 剩余存活期 %v\n", expT.Sub(now).Round(time.Second))
				}
			}
		}
	}

	fmt.Printf("\n2. 短效与防刷凭据 (Session / Anti-CSRF) - 共 %d 项:\n", len(sessionCookies))
	fmt.Printf("-------------------------------------------------------------------------\n")
	for _, c := range sessionCookies {
		expStr := "SESSION"
		if c.Expires > 0 {
			expStr = time.Unix(c.Expires, 0).Format("2006-01-02 15:04:05")
		}
		valSnippet := c.Value
		if len(valSnippet) > 20 {
			valSnippet = valSnippet[:8] + "..." + valSnippet[len(valSnippet)-6:]
		}
		fmt.Printf("  • %-22s domain=%-16s expires=%-19s val=%s\n",
			c.Name, c.Domain, expStr, valSnippet)
	}

	fmt.Printf("\n3. 统计打点与干扰项 (Analytics / Noise) - 共 %d 项:\n", len(analyticsCookies))
	fmt.Printf("-------------------------------------------------------------------------\n")
	for _, c := range analyticsCookies {
		fmt.Printf("  • %-35s domain=%-16s val=%s\n", c.Name, c.Domain, c.Value)
	}

	fmt.Printf("\n=========================================================================\n")
	fmt.Printf("               线上接口实测验证 (API Verification)\n")
	fmt.Printf("=========================================================================\n")

	client, err := douyu.NewClient(cfg.Cookies, nil)
	if err != nil {
		fmt.Printf("初始化 HTTP Client 失败: %v\n", err)
		return
	}

	// 1. 登录检查
	isLogin, loginErr := client.CheckLogin()
	fmt.Printf("• CheckLogin (/wgapi/livenc/liveweb/follow/list): isLogin=%v, err=%v\n", isLogin, loginErr)

	// 2. 背包检查
	owned := client.GetOwnedGifts()
	fmt.Printf("• GetOwnedGifts (/japi/prop/backpack/web/v1): count=%d\n", owned)
}

func isCoreAuthCookie(name string) bool {
	core := []string{
		"acf_auth", "acf_jwt_token", "acf_dmjwt_token", "dy_auth",
		"acf_stk", "acf_ltkid", "acf_uid", "acf_username", "acf_nickname",
		"acf_own_room", "wan_auth37wan", "dy_accounts_main", "LTP0", "ltp0",
	}
	for _, item := range core {
		if item == name {
			return true
		}
	}
	return false
}

func isSessionCookie(name string) bool {
	session := []string{"PHPSESSID", "acf_ccn", "post-csrfToken", "acf_ssid", "acf_web_id"}
	for _, item := range session {
		if item == name {
			return true
		}
	}
	return false
}

func isAnalyticsCookie(name string) bool {
	if strings.HasPrefix(name, "Hm_") || strings.HasPrefix(name, "_ga") || name == "HMACCOUNT" {
		return true
	}
	return false
}

// ==========================================
// 2. traffic 命令 (全量网络流量探针)
// ==========================================

type SetCookieRecord struct {
	URL        string
	SetCookie  string
	CookieName string
	Timestamp  time.Time
}

func runTraffic(args []string) {
	fs := flag.NewFlagSet("traffic", flag.ExitOnError)
	configPath := fs.String("config", "config.json", "配置文件路径")
	targetURL := fs.String("url", "https://www.douyu.com/1", "探查目标页面 URL")
	headless := fs.Bool("headless", true, "是否无头模式")
	duration := fs.Duration("wait", 10*time.Second, "页面停留观察时间")
	userDataDir := fs.String("user-data-dir", "", "可选: 指定持久化 Chrome Profile 目录")
	fs.Parse(args)

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Printf("加载配置文件失败: %v\n", err)
		return
	}

	fmt.Printf("=========================================================================\n")
	fmt.Printf("           浏览器网络流量与 Set-Cookie 拦截探针\n")
	fmt.Printf("  目标页面: %s\n", *targetURL)
	fmt.Printf("  无头模式: %v | 停留时间: %v | Profile 目录: %s\n", *headless, *duration, *userDataDir)
	fmt.Printf("=========================================================================\n\n")

	// 记录初始的核心 JWT 到期时间
	var initialJWTExp int64
	for _, c := range cfg.Cookies {
		if c.Name == "acf_jwt_token" {
			if payload, err := parseJWT(c.Value); err == nil {
				initialJWTExp = payload.Exp
				fmt.Printf("[初始状态] acf_jwt_token 签发 iat: %s, 到期 exp: %s\n",
					time.Unix(payload.Iat, 0).Format("2006-01-02 15:04:05"),
					time.Unix(payload.Exp, 0).Format("2006-01-02 15:04:05"))
			}
		}
	}

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.UserAgent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"),
		chromedp.Flag("headless", *headless),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.WindowSize(1920, 1080),
	)

	if *userDataDir != "" {
		opts = append(opts, chromedp.UserDataDir(*userDataDir))
	}

	allocCtx, cancel := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancel()

	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()

	ctx, cancel = context.WithTimeout(ctx, *duration+30*time.Second)
	defer cancel()

	var setCookieMu sync.Mutex
	var setCookieRecords []SetCookieRecord
	totalRequests := 0
	var reqMu sync.Mutex

	// 启用 Network 域监听
	chromedp.ListenTarget(ctx, func(ev interface{}) {
		switch e := ev.(type) {
		case *network.EventRequestWillBeSent:
			reqMu.Lock()
			totalRequests++
			reqMu.Unlock()
		case *network.EventResponseReceived:
			headers := e.Response.Headers
			for k, v := range headers {
				if strings.EqualFold(k, "Set-Cookie") {
					scStr := fmt.Sprintf("%v", v)
					cookieName := parseCookieName(scStr)
					setCookieMu.Lock()
					setCookieRecords = append(setCookieRecords, SetCookieRecord{
						URL:        e.Response.URL,
						SetCookie:  scStr,
						CookieName: cookieName,
						Timestamp:  time.Now(),
					})
					setCookieMu.Unlock()
				}
			}
		case *network.EventResponseReceivedExtraInfo:
			for _, hc := range e.Headers {
				// 有些版本的 Chrome 在 ExtraInfo 中包含 Set-Cookie
				if strings.Contains(fmt.Sprintf("%v", hc), "Set-Cookie") {
					setCookieMu.Lock()
					setCookieRecords = append(setCookieRecords, SetCookieRecord{
						URL:        "(ExtraInfo)",
						SetCookie:  fmt.Sprintf("%v", hc),
						CookieName: "unknown",
						Timestamp:  time.Now(),
					})
					setCookieMu.Unlock()
				}
			}
		}
	})

	var finalCookies []*network.Cookie

	err = chromedp.Run(ctx,
		network.Enable(),
		chromedp.ActionFunc(func(ctx context.Context) error {
			if len(cfg.Cookies) == 0 {
				return nil
			}
			fmt.Println(">> 正在向 Chrome 注入当前配置中的 Cookies...")
			for _, cookie := range cfg.Cookies {
				domain := cookie.Domain
				path := cookie.Path
				if path == "" {
					path = "/"
				}
				cmd := network.SetCookie(cookie.Name, cookie.Value).WithDomain(domain).WithPath(path)
				if cookie.Expires > 0 {
					expiry := cdp.TimeSinceEpoch(time.Unix(cookie.Expires, 0))
					cmd = cmd.WithExpires(&expiry)
				}
				if err := cmd.Do(ctx); err != nil {
					return fmt.Errorf("设置 Cookie %s 失败: %w", cookie.Name, err)
				}
			}
			return nil
		}),
		chromedp.Navigate(*targetURL),
		chromedp.ActionFunc(func(ctx context.Context) error {
			fmt.Printf(">> 页面已导航，正在保持 %v 观察后台异步请求与 Cookie 交互...\n", *duration)
			return nil
		}),
		chromedp.Sleep(*duration),
		chromedp.ActionFunc(func(ctx context.Context) error {
			var err error
			finalCookies, err = network.GetCookies().Do(ctx)
			return err
		}),
	)

	if err != nil {
		fmt.Printf("运行浏览器出错: %v\n", err)
		return
	}

	fmt.Printf("\n>> 页面抓包完成！期间捕获 HTTP 请求总数: %d\n", totalRequests)
	fmt.Printf(">> 捕获到下发 Set-Cookie 的响应共 %d 次:\n", len(setCookieRecords))
	fmt.Printf("-------------------------------------------------------------------------\n")

	coreRefreshed := false
	for i, r := range setCookieRecords {
		isCore := isCoreAuthCookie(r.CookieName)
		tag := "[普通/临时]"
		if isCore {
			tag = "★ [核心鉴权凭据!]"
			coreRefreshed = true
		} else if isAnalyticsCookie(r.CookieName) {
			tag = "[埋点噪音]"
		}
		u, _ := url.Parse(r.URL)
		hostPath := r.URL
		if u != nil {
			hostPath = u.Host + u.Path
		}
		fmt.Printf("  #%-2d %s Cookie: %-18s 来自: %s\n", i+1, tag, r.CookieName, hostPath)
		fmt.Printf("      Set-Cookie 原始串: %s\n", truncateStr(r.SetCookie, 100))
	}

	fmt.Printf("\n=========================================================================\n")
	fmt.Printf("                   最终 Cookie 与续命真伪断言结果\n")
	fmt.Printf("=========================================================================\n")

	var finalJWTExp int64
	for _, c := range finalCookies {
		if c.Name == "acf_jwt_token" {
			if payload, err := parseJWT(c.Value); err == nil {
				finalJWTExp = payload.Exp
				fmt.Printf("[最终状态] acf_jwt_token 签发 iat: %s, 到期 exp: %s\n",
					time.Unix(payload.Iat, 0).Format("2006-01-02 15:04:05"),
					time.Unix(payload.Exp, 0).Format("2006-01-02 15:04:05"))
			}
		}
	}

	if initialJWTExp == 0 {
		fmt.Println("【结论】初始凭据中缺少 acf_jwt_token，无法比对过期时间变化。")
	} else if finalJWTExp > initialJWTExp {
		fmt.Printf("🎉【实测断言：续期成功！】\n")
		fmt.Printf("   旧过期时间: %s -> 新过期时间: %s (延后了 %v)\n",
			time.Unix(initialJWTExp, 0).Format("2006-01-02 15:04:05"),
			time.Unix(finalJWTExp, 0).Format("2006-01-02 15:04:05"),
			time.Duration(finalJWTExp-initialJWTExp)*time.Second)
	} else {
		fmt.Printf("❌【实测断言：未能实现任何续期！】\n")
		fmt.Printf("   acf_jwt_token 到期时间仍为 %s，未后移哪怕 1 秒！\n",
			time.Unix(initialJWTExp, 0).Format("2006-01-02 15:04:05"))
		if !coreRefreshed {
			fmt.Printf("   原因：页面加载过程中，服务端未对任何核心凭据 (acf_auth, dy_auth 等) 下发 Set-Cookie。\n")
		}
	}
}

func parseCookieName(setCookieHeader string) string {
	parts := strings.Split(setCookieHeader, ";")
	if len(parts) > 0 {
		nv := strings.SplitN(parts[0], "=", 2)
		if len(nv) > 0 {
			return strings.TrimSpace(nv[0])
		}
	}
	return "unknown"
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// ==========================================
// 3. api 命令 (主动接口探测)
// ==========================================

func runAPI(args []string) {
	fs := flag.NewFlagSet("api", flag.ExitOnError)
	configPath := fs.String("config", "config.json", "配置文件路径")
	fs.Parse(args)

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Printf("加载配置文件失败: %v\n", err)
		return
	}

	fmt.Printf("=========================================================================\n")
	fmt.Printf("            Passport 与核心鉴权接口主动刷新探测\n")
	fmt.Printf("=========================================================================\n\n")

	client, err := douyu.NewClient(cfg.Cookies, func(nc []config.Cookie) {
		fmt.Println(">> 触发 Client Cookie 更新回调!")
	})
	if err != nil {
		fmt.Printf("创建客户端失败: %v\n", err)
		return
	}

	testEndpoints := []struct {
		Name   string
		Method string
		URL    string
	}{
		{"关注列表(常规登录检查)", "GET", "https://www.douyu.com/wgapi/livenc/liveweb/follow/list"},
		{"背包接口", "GET", "https://www.douyu.com/japi/prop/backpack/web/v1?rid=12306"},
		{"个人中心粉丝勋章", "GET", "https://www.douyu.com/member/cp/getFansBadgeList"},
		{"Passport设备刷新接口", "POST", "https://passport.douyu.com/lapi/did/passport/refresh"},
		{"Passport检查接口", "GET", "https://passport.douyu.com/api/v1/login/check"},
		{"Passport获取Ticket", "GET", "https://passport.douyu.com/lapi/passport/sso/ticket"},
	}

	for _, ep := range testEndpoints {
		fmt.Printf("▶ 探测接口 [%s]: %s %s\n", ep.Name, ep.Method, ep.URL)
		req, err := http.NewRequest(ep.Method, ep.URL, nil)
		if err != nil {
			fmt.Printf("  创建请求失败: %v\n", err)
			continue
		}
		if ep.Method == "POST" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		resp, err := client.Do(req)
		if err != nil {
			fmt.Printf("  请求出错: %v\n\n", err)
			continue
		}

		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		fmt.Printf("  HTTP状态码: %d\n", resp.StatusCode)
		scs := resp.Cookies()
		if len(scs) > 0 {
			fmt.Printf("  下发的 Set-Cookie 列表 (%d 个):\n", len(scs))
			for _, sc := range scs {
				fmt.Printf("    • %s=%s (expires=%v, maxAge=%d)\n",
					sc.Name, truncateStr(sc.Value, 15), sc.Expires, sc.MaxAge)
			}
		} else {
			fmt.Printf("  下发的 Set-Cookie: [无]\n")
		}
		fmt.Printf("  响应 Body 摘要: %s\n\n", truncateStr(string(body), 150))
	}
}

// ==========================================
// 4. login 命令 (持久化 Profile 实验)
// ==========================================

func runLogin(args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	profileDir := fs.String("profile-dir", "./data/chrome_profile", "持久化 Chrome Profile 目录路径")
	persist := fs.Bool("persist", true, "是否持久化存储 Profile 数据")
	outConfig := fs.String("out", "config.json", "输出新 Cookie 的目标文件")
	fs.Parse(args)

	absProfileDir, _ := filepath.Abs(*profileDir)
	if *persist {
		os.MkdirAll(absProfileDir, 0755)
		fmt.Printf(">> 使用持久化 Profile 目录: %s\n", absProfileDir)
	}

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", false),
		chromedp.Flag("disable-gpu", true),
		chromedp.UserAgent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"),
	)
	if *persist {
		opts = append(opts, chromedp.UserDataDir(absProfileDir))
	}

	allocCtx, cancel := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancel()

	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()

	ctx, cancel = context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	fmt.Println(">> 启动可视化浏览器，请在弹出的窗口中完成扫码登录...")
	fmt.Println(">> 注意：登录后请不要立刻关闭窗口，程序将等待页面跳转完成并捕获完整的 SSO 凭据！")

	var capturedCookies []*network.Cookie

	err := chromedp.Run(ctx,
		chromedp.Navigate("https://passport.douyu.com/index/login"),
		chromedp.ActionFunc(func(ctx context.Context) error {
			ticker := time.NewTicker(1 * time.Second)
			defer ticker.Stop()

			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-ticker.C:
					cookies, err := network.GetCookies().Do(ctx)
					if err != nil {
						continue
					}
					hasAuth := false
					for _, c := range cookies {
						if c.Name == "acf_uid" || c.Name == "acf_auth" {
							hasAuth = true
							break
						}
					}
					if hasAuth {
						fmt.Println(">> 检测到登录 Cookie！正在等待 6 秒以确保所有重定向与 SSO 握手完成...")
						time.Sleep(6 * time.Second)
						capturedCookies, err = storage.GetCookies().Do(ctx)
						return err
					}
				}
			}
		}),
	)

	if err != nil {
		fmt.Printf("登录捕获失败: %v\n", err)
		return
	}

	fmt.Printf(">> 成功捕获到 %d 个 Cookie（跨域包含 passport.douyu.com 全量凭证）！\n", len(capturedCookies))

	var configCookies []config.Cookie
	for _, c := range capturedCookies {
		var expires int64
		if c.Expires > 0 {
			expires = int64(c.Expires)
		}
		configCookies = append(configCookies, config.Cookie{
			Name:    c.Name,
			Value:   c.Value,
			Domain:  c.Domain,
			Path:    c.Path,
			Expires: expires,
		})
	}

	// 排序
	sort.Slice(configCookies, func(i, j int) bool {
		return configCookies[i].Name < configCookies[j].Name
	})

	cfg := &config.Config{
		Cookies: configCookies,
	}
	if err := cfg.Save(*outConfig); err != nil {
		fmt.Printf("保存配置文件失败: %v\n", err)
		return
	}

	fmt.Printf(">> 已将新凭据成功保存至 %s！\n", *outConfig)

	// 打印新凭据的 JWT 信息与 LTP0 状态
	for _, c := range configCookies {
		if c.Name == "acf_jwt_token" {
			if payload, err := parseJWT(c.Value); err == nil {
				fmt.Printf(">> 新 Token 签发 iat: %s, 到期 exp: %s (TTL: %.2f 天)\n",
					time.Unix(payload.Iat, 0).Format("2006-01-02 15:04:05"),
					time.Unix(payload.Exp, 0).Format("2006-01-02 15:04:05"),
					float64(payload.Exp-payload.Iat)/86400.0)
			}
		}
		if strings.EqualFold(c.Name, "LTP0") {
			fmt.Printf(">> ★ 捕获到长效通行证凭证 LTP0 (Domain: %s, Value前缀: %s...)\n",
				c.Domain, c.Value[:min(8, len(c.Value))])
		}
	}
}

// ==========================================
// 5. refresh 命令 (实测 safeAuth 官方换票机制)
// ==========================================

func runRefresh(args []string) {
	fs := flag.NewFlagSet("refresh", flag.ExitOnError)
	configPath := fs.String("config", "config.json", "配置文件路径")
	ltp0Flag := fs.String("ltp0", "", "手动指定 passport LTP0 长效凭据（若 config.json 中未包含）")
	fs.Parse(args)

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Printf("加载配置文件失败: %v\n", err)
		return
	}

	if *ltp0Flag != "" {
		cfg.LTP0 = *ltp0Flag
		has := false
		for i, c := range cfg.Cookies {
			if strings.EqualFold(c.Name, "LTP0") {
				cfg.Cookies[i].Value = *ltp0Flag
				has = true
				break
			}
		}
		if !has {
			cfg.Cookies = append(cfg.Cookies, config.Cookie{
				Name:    "LTP0",
				Value:   *ltp0Flag,
				Domain:  "passport.douyu.com",
				Path:    "/",
				Expires: time.Now().Add(180 * 24 * time.Hour).Unix(),
			})
		}
	}

	fmt.Printf("=========================================================================\n")
	fmt.Printf("               LTP0 + safeAuth 官方换票机制实测探针\n")
	fmt.Printf("=========================================================================\n\n")

	// 打印刷新前的凭据状态
	fmt.Println("[刷新前凭证状态]:")
	var oldExp int64
	hasLTP0 := false
	for _, c := range cfg.Cookies {
		if c.Name == "acf_jwt_token" && c.Domain == "www.douyu.com" {
			if p, err := parseJWT(c.Value); err == nil {
				oldExp = p.Exp
				fmt.Printf("  • 当前主站 acf_jwt_token 签发 iat: %s, 到期 exp: %s (剩余: %.2f 小时)\n",
					time.Unix(p.Iat, 0).Format("2006-01-02 15:04:05"),
					time.Unix(p.Exp, 0).Format("2006-01-02 15:04:05"),
					time.Until(time.Unix(p.Exp, 0)).Hours())
			}
			break
		}
		if strings.EqualFold(c.Name, "LTP0") {
			hasLTP0 = true
			fmt.Printf("  • 找到 LTP0 长效凭证 (Domain: %s, 前缀: %s...)\n", c.Domain, c.Value[:min(8, len(c.Value))])
		}
	}
	if !hasLTP0 {
		for _, c := range cfg.Cookies {
			if strings.EqualFold(c.Name, "LTP0") {
				hasLTP0 = true
				fmt.Printf("  • 找到 LTP0 长效凭证 (Domain: %s, 前缀: %s...)\n", c.Domain, c.Value[:min(8, len(c.Value))])
				break
			}
		}
	}

	if !hasLTP0 {
		fmt.Println("\n⚠️ 提示：当前配置中尚未包含 LTP0 长效凭据！")
		fmt.Println("   您可以通过两种方式获取：")
		fmt.Println("   1. 打开 Chrome 开发者工具 -> Application -> Cookies -> passport.douyu.com 复制 LTP0 值，并通过 -ltp0 参数传入；")
		fmt.Println("   2. 运行 ./probe login 重新登录一次，新版探针已会自动跨域捕获 LTP0。")
		return
	}

	client, err := douyu.NewClient(cfg.Cookies, func(nc []config.Cookie) {
		cfg.Cookies = nc
		if err := cfg.Save(*configPath); err != nil {
			fmt.Printf(">> 保存刷新后凭证至 %s 失败: %v\n", *configPath, err)
		} else {
			fmt.Printf(">> 成功将 safeAuth 换得的全新凭据回写至 %s！\n", *configPath)
		}
	})
	if err != nil {
		fmt.Printf("创建 Client 失败: %v\n", err)
		return
	}

	fmt.Println("\n>> 正在向 passport.douyu.com/lapi/passport/iframe/safeAuth 发起跨域换票请求...")
	ok, err := client.SafeAuthRefresh()
	if err != nil {
		fmt.Printf("❌ 换票失败: %v\n", err)
		return
	}

	if ok {
		fmt.Println("🎉 换票成功！服务端响应了 error: 0 并下发了最新凭证！")
		fmt.Println("[刷新后凭证状态]:")
		for _, c := range cfg.Cookies {
			if c.Name == "acf_jwt_token" && c.Domain == "www.douyu.com" {
				if p, err := parseJWT(c.Value); err == nil {
					fmt.Printf("  • 新签发 acf_jwt_token iat: %s, 到期 exp: %s (剩余: %.2f 小时)\n",
						time.Unix(p.Iat, 0).Format("2006-01-02 15:04:05"),
						time.Unix(p.Exp, 0).Format("2006-01-02 15:04:05"),
						time.Until(time.Unix(p.Exp, 0)).Hours())
					if p.Exp > oldExp {
						fmt.Printf("  ★ 确证：Token 到期时间已成功向后延伸了 %.2f 天！\n",
							float64(p.Exp-oldExp)/86400.0)
					}
				}
				break
			}
		}

		// 线上验证 CheckLogin
		fmt.Println("\n>> 正在使用换票后的全新凭据验证 CheckLogin()...")
		isLogin, loginErr := client.CheckLogin()
		fmt.Printf("  • CheckLogin 状态: isLogin=%v, err=%v\n", isLogin, loginErr)
		if isLogin {
			fmt.Println("  ★ 完美！换票后的全新凭据通过了斗鱼线上全套鉴权检验！")
		}
	}
}
