package douyu

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/SakagamiJun/douyu-glowsticks/internal/config"

	"github.com/PuerkitoBio/goquery"
	http "github.com/bogdanfinn/fhttp"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
)

// Room describes a room with a fan badge that can receive glowsticks.
type Room struct {
	RoomID     int
	AnchorName string
	ExpNeed    int
}

// CheckLogin 检查 Cookie 是否有效，返回 (是否登录成功, 网络/系统错误)
func (c *Client) CheckLogin() (bool, error) {
	req, err := http.NewRequest("GET", "https://www.douyu.com/wgapi/livenc/liveweb/follow/list", nil)
	if err != nil {
		slog.Error("创建登录检查请求失败", "error", err)
		return false, err
	}
	resp, err := c.Do(req)
	if err != nil {
		slog.Error("登录检查请求失败", "error", err)
		return false, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		slog.Error("读取登录检查响应失败", "error", err)
		return false, err
	}
	var result struct {
		Error int `json:"error"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		slog.Error("解析登录检查响应失败", "error", err)
		return false, err
	}

	if result.Error == 0 {
		slog.Info("Cookie有效, 登陆成功")
		return true, nil
	}
	slog.Error("登陆失败, 请检查Cookie有效性")
	return false, nil
}

// SafeAuthRefresh 使用 passport.douyu.com 域下的 LTP0（180天长效凭据）与 dy_did，
// 主动向斗鱼官方 SSO 换票接口 safeAuth 申请重新签发全新的核心鉴权凭据 (acf_auth, acf_stk, acf_uid 等)。
func (c *Client) SafeAuthRefresh() (bool, error) {
	var ltp0, did string
	for _, ck := range c.cookies {
		if strings.EqualFold(ck.Name, "LTP0") {
			ltp0 = ck.Value
		}
		if ck.Name == "dy_did" || ck.Name == "acf_did" {
			if did == "" || ck.Name == "dy_did" {
				did = ck.Value
			}
		}
	}

	if ltp0 == "" {
		return false, fmt.Errorf("未在配置中找到 LTP0 长效凭证（可在 passport.douyu.com 提取，有效期180天）")
	}
	if did == "" {
		return false, fmt.Errorf("未在配置中找到设备标识 dy_did")
	}

	nowMs := time.Now().UnixMilli()
	reqURL := fmt.Sprintf("https://passport.douyu.com/lapi/passport/iframe/safeAuth?client_id=1&did=%s&t=%d&_=%d&callback=axiosJsonpCallback",
		url.QueryEscape(did), nowMs, nowMs)

	req, err := http.NewRequest("GET", reqURL, nil)
	if err != nil {
		return false, fmt.Errorf("构建 safeAuth 请求失败: %w", err)
	}

	req.Header.Set("Referer", "https://www.douyu.com/")
	req.Header.Set("Origin", "https://www.douyu.com")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Cookie", fmt.Sprintf("dy_did=%s; LTP0=%s", did, ltp0))

	resp, err := c.Do(req)
	if err != nil {
		return false, fmt.Errorf("safeAuth 网络通信失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, fmt.Errorf("读取 safeAuth 响应体失败: %w", err)
	}
	bodyStr := string(body)

	if !strings.Contains(bodyStr, `"error":0`) {
		return false, fmt.Errorf("safeAuth 换票失败，返回内容: %s", bodyStr)
	}

	respCookies := resp.Cookies()
	if len(respCookies) == 0 {
		return false, fmt.Errorf("safeAuth 虽返回成功但响应头中未下发任何 Set-Cookie")
	}

	hasCoreAuth := false
	for _, rc := range respCookies {
		if rc.Name == "acf_uid" || rc.Name == "acf_auth" || rc.Name == "acf_stk" {
			hasCoreAuth = true
			break
		}
	}
	if !hasCoreAuth {
		return false, fmt.Errorf("safeAuth 响应的 Set-Cookie 中未包含核心鉴权字段 (acf_uid/acf_auth/acf_stk)")
	}

	// 核心修复：safeAuth 请求发往 passport.douyu.com，但服务端下发的大部分票据（acf_auth, acf_jwt_token, acf_stk）
	// 未显式指定 Domain，默认归入 passport 域。而在斗鱼前端架构中，这些票据必须同步作用于主站 www.douyu.com。
	// 此处显式将换得的凭据以 www.douyu.com 为目标域合并覆盖，保证主站鉴权立即生效。
	merged, changed := MergeHttpCookies(c.cookies, respCookies, "www.douyu.com")
	if changed {
		c.UpdateCookies(merged)
		if c.onCookieUpdate != nil {
			c.onCookieUpdate(merged)
		}
	}

	slog.Info("★ 通过 LTP0 成功完成 safeAuth 静默换票！已换取全新业务凭证。")
	return true, nil
}

// InteractiveLogin opens a visible browser and captures cookies after login.
func (c *Client) InteractiveLogin() ([]config.Cookie, error) {
	slog.Info("启动可视化浏览器，请在弹出的窗口中扫码或输入密码登录斗鱼...")

	profileDir, _ := filepath.Abs(filepath.Join("data", "chrome_profile"))
	_ = os.MkdirAll(profileDir, 0755)

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", false),
		chromedp.Flag("disable-gpu", true),
		chromedp.UserAgent(browserUserAgent),
		chromedp.UserDataDir(profileDir),
	)

	allocCtx, cancel := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancel()

	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()

	ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	var newCookies []*network.Cookie

	err := chromedp.Run(ctx,
		chromedp.Navigate("https://passport.douyu.com/index/login"),
		chromedp.ActionFunc(func(ctx context.Context) error {
			slog.Info("【注意】请在弹出的浏览器窗口中手动完成登录。")
			slog.Info(">>> 程序会自动检测登录 Cookie；登录成功后也可以按【回车键 (Enter)】立即检查。 <<<")

			enterPressed := make(chan struct{}, 1)
			go waitForEnter(enterPressed)

			ticker := time.NewTicker(1 * time.Second)
			defer ticker.Stop()

			for {
				var err error
				newCookies, err = network.GetCookies().Do(ctx)
				if err != nil {
					return err
				}
				if hasLoginCookie(newCookies) {
					slog.Info("检测到登录 Cookie，等待页面完成重定向与 SSO 握手...")
					time.Sleep(5 * time.Second)
					newCookies, err = storage.GetCookies().Do(ctx)
					if err != nil {
						return err
					}
					slog.Info("登录凭证捕获完成（包含全域及 passport 凭证），准备持久化。")
					return nil
				}

				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-enterPressed:
					newCookies, err = storage.GetCookies().Do(ctx)
					if err != nil {
						return err
					}
					if hasLoginCookie(newCookies) {
						slog.Info("用户确认登录，等待凭证就绪...")
						time.Sleep(3 * time.Second)
						newCookies, err = storage.GetCookies().Do(ctx)
						return err
					}
					return fmt.Errorf("未检测到登录 Cookie acf_uid，请确认已完成登录")
				case <-ticker.C:
				}
			}
		}),
	)

	if err != nil {
		return nil, fmt.Errorf("可视化登录失败: %w", err)
	}

	return networkCookiesToConfig(newCookies), nil
}

// ClaimGifts 模拟浏览器访问获取每日荧光棒
func (c *Client) ClaimGifts() ([]config.Cookie, error) {
	slog.Info("------正在获取每日荧光棒------")
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.UserAgent(browserUserAgent),
		chromedp.Flag("headless", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-blink-features", "AutomationControlled"), // 核心防风控：抹除 WebDriver 痕迹
		chromedp.WindowSize(1920, 1080),
	)

	allocCtx, cancel := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancel()

	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()

	var newCookies []*network.Cookie

	err := chromedp.Run(ctx,
		chromedp.ActionFunc(func(ctx context.Context) error {
			if len(c.cookies) == 0 {
				return nil
			}
			for _, cookie := range c.cookies {
				domain := cookie.Domain
				path := cookie.Path
				if path == "" {
					path = "/"
				}
				cmd := network.SetCookie(cookie.Name, cookie.Value).WithDomain(domain).WithPath(path)
				// 设置 Expires，防止 Cookie 变成 Session Cookie 导致服务端下发短命刷新令牌
				if cookie.Expires > 0 {
					expiry := cdp.TimeSinceEpoch(time.Unix(cookie.Expires, 0))
					cmd = cmd.WithExpires(&expiry)
				} else {
					// 没有过期时间的 Cookie，给一个 7 天的默认过期时间
					expiry := cdp.TimeSinceEpoch(time.Now().Add(7 * 24 * time.Hour))
					cmd = cmd.WithExpires(&expiry)
				}
				if err := cmd.Do(ctx); err != nil {
					return fmt.Errorf("设置浏览器 Cookie %s 失败: %w", cookie.Name, err)
				}
			}
			return nil
		}),
		chromedp.Navigate("https://www.douyu.com/1"),
		chromedp.Sleep(5*time.Second),
		chromedp.ActionFunc(func(ctx context.Context) error {
			var err error
			newCookies, err = network.GetCookies().Do(ctx)
			return err
		}),
	)

	if err != nil {
		return nil, fmt.Errorf("无头浏览器访问失败: %w", err)
	}

	return networkCookiesToConfig(newCookies), nil
}

// GetOwnedGifts 获取当前背包中的荧光棒数量
func (c *Client) GetOwnedGifts() int {
	slog.Info("------背包检查开始------")
	req, err := http.NewRequest("GET", "https://www.douyu.com/japi/prop/backpack/web/v1?rid=12306", nil)
	if err != nil {
		slog.Error("创建背包请求失败", "error", err)
		return 0
	}
	resp, err := c.Do(req)
	if err != nil {
		slog.Error("获取背包失败", "error", err)
		return 0
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		slog.Error("读取背包响应失败", "error", err)
		return 0
	}
	var result struct {
		Error int `json:"error"`
		Data  struct {
			List []struct {
				ID    int `json:"id"`
				Count int `json:"count"`
			} `json:"list"`
		} `json:"data"`
	}

	if err := json.Unmarshal(body, &result); err != nil {
		slog.Error("解析背包响应失败", "error", err)
		return 0
	}
	if result.Error != 0 {
		slog.Error("背包接口返回错误", "error", result.Error)
		return 0
	}

	for _, item := range result.Data.List {
		if item.ID == 268 {
			slog.Info(fmt.Sprintf("当前拥有荧光棒 %d 个, 给你喜欢的主播进行赠送吧", item.Count))
			slog.Info("------背包检查结束------")
			return item.Count
		}
	}
	slog.Warn("当前背包中没有任何道具")
	slog.Info("------背包检查结束------")
	return 0
}

// GetRoomList 获取粉丝勋章房间列表（带重试）
func (c *Client) GetRoomList() ([]Room, error) {
	const maxRetries = 3

	for attempt := 1; attempt <= maxRetries; attempt++ {
		rooms, err := c.getRoomListOnce()
		if err != nil {
			slog.Warn("获取粉丝勋章房间列表失败", "attempt", attempt, "maxRetries", maxRetries, "error", err)
			if attempt < maxRetries {
				slog.Info("等待 10 秒后重试...")
				time.Sleep(10 * time.Second)
			}
			continue
		}
		if len(rooms) > 0 {
			return rooms, nil
		}
		// rooms 为空但无报错，可能是页面加载异常（反爬/限流），重试
		slog.Warn("粉丝勋章房间列表为空，疑似页面异常", "attempt", attempt, "maxRetries", maxRetries)
		if attempt < maxRetries {
			slog.Info("等待 10 秒后重试...")
			time.Sleep(10 * time.Second)
		}
	}

	// 所有重试都失败，返回空列表（不报 error，由调用方决定是否是致命的）
	return nil, nil
}

// getRoomListOnce 单次获取粉丝勋章房间列表
func (c *Client) getRoomListOnce() ([]Room, error) {
	req, err := http.NewRequest("GET", "https://www.douyu.com/member/cp/getFansBadgeList", nil)
	if err != nil {
		return nil, fmt.Errorf("创建粉丝勋章请求失败: %w", err)
	}

	// 强化 Referer 伪装，避免触发 member 域的跨域拦截
	req.Header.Set("Referer", "https://www.douyu.com/member/cp")
	// 关键修复：该接口返回 HTML，显式声明 Accept 避免被 Do() 默认注入 application/json
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	// 伪装为正常浏览器导航请求
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Site", "same-origin")

	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("获取粉丝勋章页面失败: %w", err)
	}
	defer resp.Body.Close()

	// 检查 HTTP 状态码
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("粉丝勋章页面返回非 200 状态码: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取粉丝勋章页面失败: %w", err)
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(body)))
	if err != nil {
		return nil, fmt.Errorf("解析 HTML 失败: %w", err)
	}

	var rooms []Room
	doc.Find(".fans-badge-list > tbody > tr").Each(func(i int, s *goquery.Selection) {
		roomIDStr, exists := s.Attr("data-fans-room")
		if !exists {
			return
		}
		roomID, err := strconv.Atoi(roomIDStr)
		if err != nil {
			slog.Warn("解析房间号失败", "room", roomIDStr, "error", err)
			return
		}

		anchorName := strings.TrimSpace(s.Find(".anchor--name").Text())

		// 解析经验值，HTML里的格式可能类似于: 1234 / 5000 或者带空格
		expText := s.Find("td").Eq(2).Text()
		expText = strings.ReplaceAll(expText, " ", "") // 丢弃所有空格
		parts := strings.Split(expText, "/")
		expNeed := 0
		if len(parts) == 2 {
			expNow, errNow := strconv.ParseFloat(parts[0], 64)
			expUp, errUp := strconv.ParseFloat(parts[1], 64)
			if errNow == nil && errUp == nil {
				expNeed = int(expUp - expNow)
			}
		}

		rooms = append(rooms, Room{
			RoomID:     roomID,
			AnchorName: anchorName,
			ExpNeed:    expNeed,
		})
	})

	// 诊断日志：当解析出 0 个房间时，输出响应详情帮助定位问题
	if len(rooms) == 0 {
		contentType := resp.Header.Get("Content-Type")
		bodySnippet := string(body)
		if len(bodySnippet) > 500 {
			bodySnippet = bodySnippet[:500] + "... [truncated]"
		}
		slog.Warn("解析粉丝勋章 HTML 得到 0 个房间",
			"status", resp.StatusCode,
			"content-type", contentType,
			"body_length", len(body),
			"body_snippet", bodySnippet,
		)
	}

	return rooms, nil
}

// Donate 赠送荧光棒
func (c *Client) Donate(count int, roomID int) bool {
	donateUrl := "https://www.douyu.com/japi/prop/donate/mainsite/v2"
	data := fmt.Sprintf(`propId=268&propCount=%d&roomId=%d&bizExt={"yzxq":{}}`, count, roomID)

	req, err := http.NewRequest("POST", donateUrl, strings.NewReader(data))
	if err != nil {
		slog.Error("创建赠送请求失败", "roomId", roomID, "error", err)
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.Do(req)
	if err != nil {
		slog.Error("赠送请求失败", "roomId", roomID, "error", err)
		return false
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		slog.Error("读取赠送响应失败", "roomId", roomID, "error", err)
		return false
	}
	var result struct {
		Error int    `json:"error"`
		Msg   string `json:"msg"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		slog.Error("解析赠送响应失败", "roomId", roomID, "error", err)
		return false
	}

	if result.Error == 0 {
		slog.Info(fmt.Sprintf("向房间号 %d 赠送荧光棒 %d 个成功", roomID, count))
		return true
	} else {
		slog.Error(fmt.Sprintf("向房间号 %d 赠送荧光棒失败, 原因: %s", roomID, result.Msg))
		return false
	}
}

func waitForEnter(done chan<- struct{}) {
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		if err != io.EOF {
			slog.Warn("读取终端输入失败，将继续自动检测登录状态", "error", err)
		}
		return
	}

	select {
	case done <- struct{}{}:
	default:
	}
}

func hasLoginCookie(cookies []*network.Cookie) bool {
	for _, c := range cookies {
		if c.Name == "acf_uid" {
			return true
		}
	}
	return false
}
