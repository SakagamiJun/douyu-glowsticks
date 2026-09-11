package douyu

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/SakagamiJun/douyu-glowsticks/internal/config"

	http "github.com/bogdanfinn/fhttp"
	"github.com/chromedp/cdproto/network"
)

// MergeRawCookies 合并旧的 Cookie 结构数组和新的 Cookie 数组。
// Cookie 在浏览器中以 Name + Domain + Path 为唯一键；不同 Domain 的同名 Cookie 可以合法共存。
func MergeRawCookies(oldCookies []config.Cookie, newCookies []config.Cookie) ([]config.Cookie, bool) {
	if len(newCookies) == 0 {
		return oldCookies, false
	}

	cookieMap := make(map[string]config.Cookie)
	for _, c := range normalizeCookieList(oldCookies) {
		cookieMap[cookieKey(c)] = c
	}

	for _, nc := range newCookies {
		nc = normalizeCookie(nc)
		if nc.Name == "" {
			continue
		}
		cookieMap[cookieKey(nc)] = nc
	}

	merged := make([]config.Cookie, 0, len(cookieMap))
	for _, c := range cookieMap {
		merged = append(merged, c)
	}
	merged = sortCookieList(merged)

	if cookiesEqual(sortCookieList(normalizeCookieList(oldCookies)), merged) {
		return oldCookies, false
	}

	return merged, true
}

// MergeHttpCookies 合并 http.Cookie 到 config.Cookie，并处理 Set-Cookie 删除语义。
func MergeHttpCookies(oldCookies []config.Cookie, newHttpCookies []*http.Cookie, fallbackDomain string) ([]config.Cookie, bool) {
	if len(newHttpCookies) == 0 {
		return oldCookies, false
	}

	cookieMap := make(map[string]config.Cookie)
	for _, c := range normalizeCookieList(oldCookies) {
		cookieMap[cookieKey(c)] = c
	}

	for _, hc := range newHttpCookies {
		if hc == nil {
			continue
		}

		nc := httpCookieToConfig(hc, fallbackDomain)
		if nc.Name == "" {
			continue
		}
		key := cookieKey(nc)
		if isExpiredHTTPCookie(hc) {
			delete(cookieMap, key)
		} else {
			cookieMap[key] = nc
		}
	}

	merged := make([]config.Cookie, 0, len(cookieMap))
	for _, c := range cookieMap {
		merged = append(merged, c)
	}
	merged = sortCookieList(merged)

	if cookiesEqual(sortCookieList(normalizeCookieList(oldCookies)), merged) {
		return oldCookies, false
	}

	return merged, true
}

func httpCookieToConfig(hc *http.Cookie, fallbackDomain string) config.Cookie {
	domain := hc.Domain
	if domain == "" {
		domain = fallbackDomain
	}
	var expires int64
	if !hc.Expires.IsZero() {
		expires = hc.Expires.Unix()
	} else if hc.MaxAge > 0 {
		expires = time.Now().Add(time.Duration(hc.MaxAge) * time.Second).Unix()
	}
	return normalizeCookie(config.Cookie{
		Name:    hc.Name,
		Value:   hc.Value,
		Domain:  domain,
		Path:    hc.Path,
		Expires: expires,
	})
}

func networkCookiesToConfig(cookies []*network.Cookie) []config.Cookie {
	var out []config.Cookie
	for _, c := range cookies {
		var expires int64
		if c.Expires > 0 {
			expires = int64(c.Expires)
		}
		out = append(out, normalizeCookie(config.Cookie{
			Name:    c.Name,
			Value:   c.Value,
			Domain:  c.Domain,
			Path:    c.Path,
			Expires: expires,
		}))
	}
	return out
}

// CookiesToStr 把 Cookie 结构体数组转成用于 HTTP Header 的字符串
func CookiesToStr(cookies []config.Cookie) string {
	return cookiesToHeader(cookies, "", "")
}

func cookiesToHeader(cookies []config.Cookie, host string, requestPath string) string {
	host = normalizeDomain(host)
	requestPath = normalizePath(requestPath)

	selected := make([]config.Cookie, 0, len(cookies))
	for _, c := range normalizeCookieList(cookies) {
		if host != "" && !domainMatchesHost(c.Domain, host) {
			continue
		}
		if !pathMatches(c.Path, requestPath) {
			continue
		}
		selected = append(selected, c)
	}

	sort.SliceStable(selected, func(i, j int) bool {
		leftPath := normalizePath(selected[i].Path)
		rightPath := normalizePath(selected[j].Path)
		if len(leftPath) != len(rightPath) {
			return len(leftPath) > len(rightPath)
		}

		leftDomainScore := domainSpecificity(selected[i].Domain, host)
		rightDomainScore := domainSpecificity(selected[j].Domain, host)
		if leftDomainScore != rightDomainScore {
			return leftDomainScore > rightDomainScore
		}

		return cookieKey(selected[i]) < cookieKey(selected[j])
	})

	parts := make([]string, 0, len(selected))
	for _, c := range selected {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

func normalizeCookieList(cookies []config.Cookie) []config.Cookie {
	cookieMap := make(map[string]config.Cookie)
	for _, c := range cookies {
		c = normalizeCookie(c)
		if c.Name == "" {
			continue
		}
		cookieMap[cookieKey(c)] = c
	}

	out := make([]config.Cookie, 0, len(cookieMap))
	for _, c := range cookieMap {
		out = append(out, c)
	}
	return sortCookieList(out)
}

func normalizeCookie(c config.Cookie) config.Cookie {
	c.Name = strings.TrimSpace(c.Name)
	c.Domain = normalizeDomain(c.Domain)
	if c.Path == "" {
		c.Path = "/"
	}
	return c
}

func normalizeDomain(domain string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(domain)), ".")
}

func normalizePath(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

func cookieKey(c config.Cookie) string {
	return c.Name + "|" + normalizeDomain(c.Domain) + "|" + normalizePath(c.Path)
}

func domainMatchesHost(domain string, host string) bool {
	domain = normalizeDomain(domain)
	host = normalizeDomain(host)
	if domain == "" || host == "" {
		return domain == host
	}
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func pathMatches(cookiePath string, requestPath string) bool {
	cookiePath = normalizePath(cookiePath)
	requestPath = normalizePath(requestPath)
	if requestPath == cookiePath {
		return true
	}
	if !strings.HasPrefix(requestPath, cookiePath) {
		return false
	}
	return strings.HasSuffix(cookiePath, "/") || requestPath[len(cookiePath)] == '/'
}

func domainSpecificity(domain string, host string) int {
	domain = normalizeDomain(domain)
	host = normalizeDomain(host)
	if domain == "" {
		return 0
	}
	if domain == host {
		return len(domain) + 1000
	}
	return len(domain)
}

func isExpiredHTTPCookie(cookie *http.Cookie) bool {
	if cookie.MaxAge < 0 {
		return true
	}
	return !cookie.Expires.IsZero() && cookie.Expires.Before(time.Now())
}

func sortCookieList(cookies []config.Cookie) []config.Cookie {
	out := append([]config.Cookie(nil), cookies...)
	sort.Slice(out, func(i, j int) bool {
		return cookieKey(out[i]) < cookieKey(out[j])
	})
	return out
}

func cookiesEqual(a []config.Cookie, b []config.Cookie) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if normalizeCookie(a[i]) != normalizeCookie(b[i]) {
			return false
		}
	}
	return true
}

// JWTPayload 表示斗鱼 JWT Token 中的关键数据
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

// ParseJWTPayload 解析 JWT 格式的 Cookie（如 acf_jwt_token）
func ParseJWTPayload(tokenStr string) (*JWTPayload, error) {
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

// findMainJWTToken 寻找并返回主站核心业务的 acf_jwt_token（优先 www.douyu.com 或主站域，排除 msg.douyu.com 等非业务子域）
func findMainJWTToken(cookies []config.Cookie) *config.Cookie {
	var target *config.Cookie
	for i, c := range cookies {
		if c.Name == "acf_jwt_token" {
			dom := normalizeDomain(c.Domain)
			if dom == "www.douyu.com" {
				return &cookies[i]
			}
			if dom != "msg.douyu.com" && (target == nil || target.Domain == "msg.douyu.com") {
				target = &cookies[i]
			}
		}
	}
	return target
}

// GetTokenTTL 从 Cookies 中提取核心业务 acf_jwt_token 并计算剩余生存时间和过期时间
func GetTokenTTL(cookies []config.Cookie) (time.Duration, time.Time, error) {
	target := findMainJWTToken(cookies)
	if target == nil {
		return 0, time.Time{}, fmt.Errorf("未找到核心业务 acf_jwt_token")
	}
	payload, err := ParseJWTPayload(target.Value)
	if err != nil {
		return 0, time.Time{}, err
	}
	expTime := time.Unix(payload.Exp, 0)
	return time.Until(expTime), expTime, nil
}

// IsAuthRefreshed 严格判断核心鉴权 Token 是否发生了真正的后移续期，绝不将统计打点或临时 Cookie 的变动视为续命
func IsAuthRefreshed(oldCookies, newCookies []config.Cookie) (bool, string) {
	var oldExp, newExp int64
	var oldAuth, newAuth string

	if oldToken := findMainJWTToken(oldCookies); oldToken != nil {
		if p, err := ParseJWTPayload(oldToken.Value); err == nil {
			oldExp = p.Exp
		}
	}
	if newToken := findMainJWTToken(newCookies); newToken != nil {
		if p, err := ParseJWTPayload(newToken.Value); err == nil {
			newExp = p.Exp
		}
	}

	for _, c := range oldCookies {
		if c.Name == "acf_auth" && (oldAuth == "" || normalizeDomain(c.Domain) == "www.douyu.com") {
			oldAuth = c.Value
		}
	}
	for _, c := range newCookies {
		if c.Name == "acf_auth" && (newAuth == "" || normalizeDomain(c.Domain) == "www.douyu.com") {
			newAuth = c.Value
		}
	}

	if oldExp > 0 && newExp > oldExp {
		extended := time.Duration(newExp-oldExp) * time.Second
		return true, fmt.Sprintf("acf_jwt_token 过期时间已后移 %v (新过期时刻: %s)", extended, time.Unix(newExp, 0).Format("2006-01-02 15:04:05"))
	}

	if oldAuth != "" && newAuth != "" && oldAuth != newAuth {
		return true, "acf_auth 核心身份凭证已更新"
	}

	return false, ""
}
