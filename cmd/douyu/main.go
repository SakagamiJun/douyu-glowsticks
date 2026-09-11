package main

import (
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"os"

	"time"

	"github.com/SakagamiJun/douyu-glowsticks/internal/config"
	"github.com/SakagamiJun/douyu-glowsticks/internal/douyu"
	"github.com/SakagamiJun/douyu-glowsticks/internal/notify"
)

var Version = "dev"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	slog.Info("开始启动斗鱼荧光棒赠送程序...", "version", Version)

	// 网络检查逻辑
	if !waitForNetwork() {
		slog.Error("网络检查失败，重试次数耗尽，程序退出")
		os.Exit(1)
	}

	cfg, err := config.Load("config.json")
	if err != nil {
		slog.Error("配置加载失败", "error", err)
		os.Exit(1)
	}

	client, err := douyu.NewClient(cfg.Cookies, func(newCookies []config.Cookie) {
		cfg.Cookies = newCookies
		if err := cfg.Save("config.json"); err != nil {
			slog.Error("自动保存新 Cookie 失败", "error", err)
		} else {
			slog.Debug("自动保存新 Cookie 成功")
		}
	})
	if err != nil {
		slog.Error("初始化斗鱼客户端失败", "error", err)
		os.Exit(1)
	}

	// 检查当前凭证生命周期与到期时间
	ttl, expireAt, err := douyu.GetTokenTTL(cfg.Cookies)
	needsRefresh := false
	if err == nil {
		hours := ttl.Hours()
		slog.Info("当前登录凭证生命周期", "remaining_hours", fmt.Sprintf("%.1f小时", hours), "expire_at", expireAt.Format("2006-01-02 15:04:05"))
		// 若剩余寿命 < 48 小时，主动通过 LTP0 通道发起静默换票
		if hours < 48 {
			slog.Info("登录凭证即将于 48 小时内到期或已到期，尝试通过 LTP0 safeAuth 通道静默换票...")
			needsRefresh = true
		}
	} else {
		// 未找到有效 JWT 凭证，尝试通过 safeAuth 换取
		needsRefresh = true
	}

	if needsRefresh {
		if ok, refErr := client.SafeAuthRefresh(); ok {
			slog.Info("🎉 LTP0 safeAuth 静默换票成功，核心凭据已刷新！")
			if newTTL, newExp, newErr := douyu.GetTokenTTL(cfg.Cookies); newErr == nil {
				slog.Info("刷新后凭证生命周期", "remaining_hours", fmt.Sprintf("%.1f小时", newTTL.Hours()), "expire_at", newExp.Format("2006-01-02 15:04:05"))
			}
		} else {
			slog.Debug("主动换票跳过或未完成", "reason", refErr)
		}
	}

	slog.Info("------登录检查开始------")
	var isLogin bool
	var loginErr error
	maxRetries := 3
	for i := 0; i <= maxRetries; i++ {
		isLogin, loginErr = client.CheckLogin()
		if loginErr == nil {
			break // 网络请求成功（无论是否登录过期），跳出重试循环
		}
		if i < maxRetries {
			slog.Warn("登录检查网络请求失败，等待重试", "retry", i+1, "maxRetries", maxRetries, "wait", "5m")
			time.Sleep(5 * time.Minute)
		}
	}
	slog.Info("------登录检查结束------")

	if loginErr != nil {
		slog.Error("登录检查经过多次重试依然失败，疑似网络环境异常，任务中止", "error", loginErr)
		os.Exit(1)
	}

	if !isLogin {
		// 挽救机制：使用 LTP0 尝试最后一次紧急静默换票
		slog.Info("登录检查未通过，尝试使用 LTP0 发起紧急静默续签...")
		if ok, refErr := client.SafeAuthRefresh(); ok {
			slog.Info("🎉 紧急静默换票成功！正在重新验证登录状态...")
			isLogin, _ = client.CheckLogin()
		} else {
			slog.Warn("紧急静默换票失败", "error", refErr)
		}
	}

	if !isLogin {
		if !isInteractive() {
			slog.Error("登录凭证已失效且无法自动续签，当前处于后台定时任务环境，无法唤起扫码界面！任务终止。")
			notify.SendNotification("斗鱼荧光棒登录已失效", "定时任务登录已失效且长效凭据已过期，请在终端手动运行 ./douyu-glowsticks 重新扫码！")
			os.Exit(1)
		}

		slog.Warn("未登录或 Cookie 已失效，准备唤起浏览器进行可视化扫码登录...")
		newCookies, err := client.InteractiveLogin()
		if err != nil || len(newCookies) == 0 {
			slog.Error("可视化登录失败，任务终止", "error", err)
			os.Exit(1)
		}

		mergedCookies, changed := douyu.MergeRawCookies(cfg.Cookies, newCookies)
		client.UpdateCookies(mergedCookies)
		if changed {
			slog.Info("检测到可视化登录 Cookie 生成，正在持久化到本地...")
			cfg.Cookies = mergedCookies
			if err := cfg.Save("config.json"); err != nil {
				slog.Error("保存新 Cookie 失败", "error", err)
			} else {
				slog.Info("新 Cookie 已成功保存，恢复正常执行流程！")
			}
		}
	}

	// 1. 获取每日荧光棒与检查背包（支持未获取到时等待 60 秒重试，最多重试 2 次，重试时重新走换票与获取全流程）
	var own int
	maxGiftRetries := 2
	for attempt := 0; attempt <= maxGiftRetries; attempt++ {
		if attempt > 0 {
			slog.Warn("背包中未检测到荧光棒，等待 60 秒后重新走全流程重试...", "retry", attempt, "maxRetries", maxGiftRetries)
			time.Sleep(60 * time.Second)

			// 重新走一遍流程：重新执行 safeAuth 静默换票与登录检查
			slog.Info("正在重新执行 safeAuth 静默换票与登录检查流程...")
			if ok, refErr := client.SafeAuthRefresh(); ok {
				slog.Info("🎉 重试流程中 safeAuth 静默换票成功！")
			} else {
				slog.Warn("重试流程中 safeAuth 静默换票未成功", "error", refErr)
			}
			if isLogin, checkErr := client.CheckLogin(); !isLogin || checkErr != nil {
				slog.Warn("重试流程中登录状态检查异常", "isLogin", isLogin, "error", checkErr)
			}
		}

		newCookies, err := client.ClaimGifts()
		if err != nil {
			slog.Error("获取每日荧光棒失败", "error", err)
		} else if len(newCookies) > 0 {
			var safeCookies []config.Cookie
			for _, c := range newCookies {
				if c.Value == "" || c.Value == "0" || c.Value == "null" {
					continue
				}
				safeCookies = append(safeCookies, c)
			}

			isRefreshed, detail := douyu.IsAuthRefreshed(cfg.Cookies, safeCookies)
			mergedCookies, changed := douyu.MergeRawCookies(cfg.Cookies, safeCookies)
			if changed {
				cfg.Cookies = mergedCookies
				if err := cfg.Save("config.json"); err != nil {
					slog.Error("保存新 Cookie 失败", "error", err)
				} else {
					client.UpdateCookies(mergedCookies)
				}
			}
			if isRefreshed {
				slog.Info("★ 检测到核心鉴权 Token 真实续签成功！", "detail", detail)
			} else {
				slog.Info("获取每日荧光棒完成（核心鉴权凭证无变更）")
			}
		}

		// 2. 检查背包
		own = client.GetOwnedGifts()
		if own > 0 {
			break
		}
	}

	if own == 0 {
		slog.Warn("重试结束，背包中仍没有荧光棒，无法执行赠送，任务即将结束")
		return
	}

	slog.Info("当前选择模式为: 平均分配模式")

	// 3. 获取房间列表
	rooms, err := client.GetRoomList()
	if err != nil {
		slog.Error("获取房间列表失败", "error", err)
		return
	}

	if len(rooms) == 0 {
		slog.Warn("没有找到任何带有粉丝勋章的房间")
		return
	}

	// 4. 计算分配并赠送 (修复原版的数学分配漏洞)
	everyGive := own / len(rooms)
	remainder := own % len(rooms)

	slog.Info("------开始捐赠荧光棒------")
	attemptedDonations := 0
	failedRooms := make([]int, 0)
	for i, room := range rooms {
		countToGive := everyGive
		// 将余数依次分配给前面的房间，确保总数绝对精确且不会出现负数
		if i < remainder {
			countToGive++
		}

		if countToGive > 0 {
			attemptedDonations++
			if !client.Donate(countToGive, room.RoomID) {
				failedRooms = append(failedRooms, room.RoomID)
			}

			// 防风控：随机休眠 2~5 秒，模拟真人操作（如果不是最后一个需要送礼的房间）
			if i < len(rooms)-1 {
				sleepTime := time.Duration(rand.Intn(4)+2) * time.Second
				slog.Info("伪装休眠中...", "duration", sleepTime)
				time.Sleep(sleepTime)
			}
		}
	}
	slog.Info("------荧光棒捐赠结束------")
	if len(failedRooms) > 0 {
		slog.Error("部分房间赠送失败，任务以失败状态结束", "failed", len(failedRooms), "attempted", attemptedDonations, "rooms", failedRooms)
		os.Exit(1)
	}

	// 5. 打印升级所需经验
	for _, room := range rooms {
		slog.Info("升级经验状态", "room", room.RoomID, "anchor", room.AnchorName, "need_exp", room.ExpNeed)
	}
}

// waitForNetwork 检查网络连接，失败则重试
func waitForNetwork() bool {
	for i := 1; i <= 5; i++ {
		// 尝试连接斗鱼首页，超时时间 5s
		conn, err := net.DialTimeout("tcp", "www.douyu.com:443", 5*time.Second)
		if err == nil {
			conn.Close()
			slog.Info("网络检查通过")
			return true
		}

		slog.Warn("网络连接异常，将在 120s 后重试", "attempt", i, "max_attempts", 5, "error", err)
		if i < 5 {
			time.Sleep(120 * time.Second)
		}
	}
	return false
}

// isInteractive 检测当前进程是否处于可交互的终端环境（非后台定时任务）
func isInteractive() bool {
	fileInfo, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (fileInfo.Mode() & os.ModeCharDevice) != 0
}
