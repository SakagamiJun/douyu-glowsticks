package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Cookie stores one structured browser cookie entry.
type Cookie struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	Domain  string `json:"domain"`
	Path    string `json:"path"`
	Expires int64  `json:"expires,omitempty"` // Unix timestamp in seconds; 0 or omitted means session cookie
}

// Config stores the local runtime configuration.
type Config struct {
	Cookie  string   `json:"cookie,omitempty"`
	Cookies []Cookie `json:"cookies"`
	PushKey string   `json:"push_key"`
	LTP0    string   `json:"ltp0,omitempty"` // 180天长效凭证，可从 passport.douyu.com 提取
}

// Load reads configuration from path and migrates legacy Cookie strings.
func Load(path string) (*Config, error) {
	file, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// 文件不存在，创建一个范例配置文件
			template := &Config{
				Cookie:  "请在这里填入你的真实斗鱼 Cookie",
				PushKey: "可选：填入微信推送 Key",
			}
			if saveErr := template.Save(path); saveErr != nil {
				return nil, fmt.Errorf("配置文件不存在，且创建范例文件失败: %w", saveErr)
			}
			return nil, fmt.Errorf("配置文件 %s 不存在，已为您创建范例文件，请填写后再运行", path)
		}
		return nil, fmt.Errorf("读取配置文件失败: %w", err)
	}

	var cfg Config
	if err := json.Unmarshal(file, &cfg); err != nil {
		return nil, fmt.Errorf("解析配置文件失败: %w", err)
	}

	// 支持从环境变量 DOUYU_LTP0 注入
	if envLTP0 := os.Getenv("DOUYU_LTP0"); envLTP0 != "" && cfg.LTP0 == "" {
		cfg.LTP0 = envLTP0
	}

	// 若配置了 LTP0，自动确保其存在于 Cookies 列表中
	if cfg.LTP0 != "" {
		hasLTP0 := false
		for _, c := range cfg.Cookies {
			if strings.EqualFold(c.Name, "LTP0") {
				hasLTP0 = true
				break
			}
		}
		if !hasLTP0 {
			cfg.Cookies = append(cfg.Cookies, Cookie{
				Name:    "LTP0",
				Value:   cfg.LTP0,
				Domain:  "passport.douyu.com",
				Path:    "/",
				Expires: 0,
			})
		}
	}

	// 兼容旧版本的单字符串 Cookie 配置
	if len(cfg.Cookies) == 0 && cfg.Cookie != "" && cfg.Cookie != "请在这里填入你的真实斗鱼 Cookie" {
		cfg.Cookies = ParseRawCookie(cfg.Cookie)
		cfg.Cookie = "" // 清空旧的字段
		// 自动保存为新格式
		if err := cfg.Save(path); err != nil {
			return nil, fmt.Errorf("迁移配置为结构化 Cookie 后保存失败: %w", err)
		}
	}

	return &cfg, nil
}

// ParseRawCookie parses a legacy Cookie header string into structured cookies.
func ParseRawCookie(raw string) []Cookie {
	var cookies []Cookie
	for _, part := range strings.Split(raw, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 {
			cookies = append(cookies, Cookie{
				Name:   kv[0],
				Value:  kv[1],
				Domain: ".douyu.com", // 默认作用域
				Path:   "/",
			})
		}
	}
	return cookies
}

// Save 将当前配置安全地写回到本地 JSON 文件
func (cfg *Config) Save(path string) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("创建临时配置文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return fmt.Errorf("设置临时配置文件权限失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("写入临时配置文件失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("同步临时配置文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭临时配置文件失败: %w", err)
	}

	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换配置文件失败: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		return fmt.Errorf("设置配置文件权限失败: %w", err)
	}
	return nil
}
