// Web 会话验证凭证与同源上下文管理:外部/内置浏览器常驻页复用、容量 2 枚的一次性热备池与活跃期滑动预热。
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/google/uuid"
)

const (
	recaptchaSitekey       = "6LfR4RwqAAAAAEvptRw9zohw7HeDU6NCqtAnJk1i"
	recaptchaAction        = "playground"
	activeKeepWarmWindow   = 20 * time.Minute
	maxHarvestsBeforeReset = 120
	tokenPoolTargetSize    = 2
	edgeBeaconURL          = "https://public-platform.r2.fish.audio/assets/brand-mark.png"
)

type webSessionMeta struct {
	ua     string
	cookie string
	beacon string
}

type pooledToken struct {
	tok string
	at  time.Time
}

var (
	activeSessionMeta atomic.Value // stores webSessionMeta
	directEdgeBeacon  atomic.Value // stores string (_fa_b fetched directly by upClient)
	directBeaconMu    sync.Mutex
	directBeaconAt    time.Time
	ampDeviceID       = uuid.NewString()
	ampSessionID      = strconv.FormatInt(time.Now().UnixMilli(), 10)
)

func currentBrowserUA() string {
	if v, ok := activeSessionMeta.Load().(webSessionMeta); ok && v.ua != "" {
		return v.ua
	}
	return browserUA
}

// ensureEdgeBeacon 通过与 POST /task 相同的 upClient 获取 _fa_b 会话标识(6 小时有效,每 90 分钟刷新一次)。
func ensureEdgeBeacon() string {
	if v, ok := directEdgeBeacon.Load().(string); ok && v != "" && time.Since(directBeaconAt) < 90*time.Minute {
		return v
	}
	directBeaconMu.Lock()
	defer directBeaconMu.Unlock()
	if v, ok := directEdgeBeacon.Load().(string); ok && v != "" && time.Since(directBeaconAt) < 90*time.Minute {
		return v
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", edgeBeaconURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", currentBrowserUA())
	req.Header.Set("Referer", "https://fish.audio/")
	req.Header.Set("Origin", "https://fish.audio")
	resp, err := upClient.Do(req)
	if err != nil {
		return ""
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Name == "_fa_b" && c.Value != "" {
			directEdgeBeacon.Store(c.Value)
			directBeaconAt = time.Now()
			return c.Value
		}
	}
	return ""
}

// applyWebSessionHeaders 为上游 /task 请求附加完整同源会话头。
func applyWebSessionHeaders(h map[string]string) {
	h["x-fish-amp-device-id"] = ampDeviceID
	h["x-fish-amp-session-id"] = ampSessionID

	meta, _ := activeSessionMeta.Load().(webSessionMeta)
	if meta.ua != "" {
		h["User-Agent"] = meta.ua
	}
	beacon := meta.beacon
	if beacon == "" {
		beacon = ensureEdgeBeacon()
	}
	if beacon != "" {
		h["x-fish-edge-beacon"] = beacon
	}
	cookie := meta.cookie
	if beacon != "" && !strings.Contains(cookie, "_fa_b=") {
		if cookie != "" {
			cookie = cookie + "; _fa_b=" + beacon
		} else {
			cookie = "_fa_b=" + beacon
		}
	}
	if cookie != "" {
		h["Cookie"] = cookie
	}
	elapsedMs := 18000 + rand.IntN(25000)
	pm := 14 + rand.IntN(16)
	pc := 2 + rand.IntN(4)
	kd := 4 + rand.IntN(8)
	h["x-fish-client-signals"] = fmt.Sprintf("v1;bd=1;bk=;wd=0;sw=0;pm=%d;pc=%d;kd=%d;sc=1;ms=%d", pm, pc, kd, elapsedMs)
}

func recaptchaTTL() time.Duration {
	return time.Duration(envInt("RECAPTCHA_TTL_SECONDS", 75)) * time.Second
}

var (
	poolMu          sync.Mutex
	tokenPool       []pooledToken
	harvestMu       sync.Mutex
	recaptchaPage   *rod.Page
	recaptchaKill   func()
	recaptchaCount  int
	pageBornAt      time.Time
	prefetchRunning atomic.Bool
	lastTTSActivity atomic.Int64
)

func noteTTSActivity() {
	lastTTSActivity.Store(time.Now().Unix())
}

// popValidTokenLocked 从一次性热备池取出一枚未过期的凭证(调用方持 poolMu)。
func popValidTokenLocked(ttl time.Duration) (string, int) {
	now := time.Now()
	valid := tokenPool[:0]
	for _, item := range tokenPool {
		if item.tok != "" && now.Sub(item.at) < ttl {
			valid = append(valid, item)
		}
	}
	tokenPool = valid
	if len(tokenPool) == 0 {
		return "", 0
	}
	picked := tokenPool[0]
	tokenPool = tokenPool[1:]
	return picked.tok, len(tokenPool)
}

func poolValidCount(ttl time.Duration) int {
	poolMu.Lock()
	defer poolMu.Unlock()
	now := time.Now()
	valid := tokenPool[:0]
	for _, item := range tokenPool {
		if item.tok != "" && now.Sub(item.at) < ttl {
			valid = append(valid, item)
		}
	}
	tokenPool = valid
	return len(tokenPool)
}

func pushTokenToPool(tok string) {
	if tok == "" {
		return
	}
	ttl := recaptchaTTL()
	poolMu.Lock()
	defer poolMu.Unlock()
	now := time.Now()
	valid := tokenPool[:0]
	for _, item := range tokenPool {
		if item.tok != "" && now.Sub(item.at) < ttl {
			valid = append(valid, item)
		}
	}
	valid = append(valid, pooledToken{tok: tok, at: now})
	if len(valid) > tokenPoolTargetSize+1 {
		valid = valid[len(valid)-(tokenPoolTargetSize+1):]
	}
	tokenPool = valid
}

func clearTokenPool() {
	poolMu.Lock()
	tokenPool = nil
	poolMu.Unlock()
}

func recaptchaToken(force bool) (string, error) {
	return getRecaptchaToken(force, false)
}

// getRecaptchaToken 一次性弹出热备池中的鲜活凭证并后台自动补齐;池空或 force=true 时同步收割。
func getRecaptchaToken(force, resetPage bool) (string, error) {
	noteTTSActivity()
	ttl := recaptchaTTL()

	if !force && !resetPage {
		poolMu.Lock()
		tok, remain := popValidTokenLocked(ttl)
		poolMu.Unlock()
		if tok != "" {
			if remain < tokenPoolTargetSize {
				triggerAsyncRefill()
			}
			return tok, nil
		}
	} else {
		clearTokenPool()
	}

	tok, err := harvestOneSync(resetPage)
	if err != nil {
		return "", err
	}
	triggerAsyncRefill()
	return tok, nil
}

func triggerAsyncRefill() {
	if !prefetchRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer prefetchRunning.Store(false)
		ttl := recaptchaTTL()
		for poolValidCount(ttl) < tokenPoolTargetSize {
			tok, err := harvestOneSync(false)
			if err != nil {
				logf("[recaptcha] 后台补池未完成: %v", err)
				return
			}
			pushTokenToPool(tok)
		}
	}()
}

func harvestOneSync(resetPage bool) (string, error) {
	harvestMu.Lock()
	defer harvestMu.Unlock()

	if resetPage {
		resetRecaptchaLocked()
	}

	token, err := harvestRecaptchaLocked()
	if err != nil {
		resetRecaptchaLocked()
		if token, err = harvestRecaptchaLocked(); err != nil {
			return "", err
		}
	}
	return token, nil
}

var recaptchaDir = filepath.Join(profileRoot, "_recaptcha")

func shouldUseHeadedBrowser() bool {
	if v := os.Getenv("RECAPTCHA_HEADED"); v != "" {
		return v == "1"
	}
	return loginDisabled && os.Getenv("DISPLAY") != ""
}

// connectExternalCDP 连接外部常驻浏览器实例;断开时绝不发送 Browser.close 以免关闭外部共享浏览器进程!
func connectExternalCDP() (*rod.Browser, error) {
	raw := strings.TrimSpace(os.Getenv("RECAPTCHA_CDP_URL"))
	if raw == "" {
		return nil, errors.New("not configured")
	}
	wsURL := raw
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		u, err := url.Parse(raw)
		if err != nil {
			return nil, err
		}
		host := u.Hostname()
		if net.ParseIP(host) == nil && host != "localhost" {
			if ips, lerr := net.LookupHost(host); lerr == nil && len(ips) > 0 {
				host = ips[0]
			}
		}
		targetHost := host
		if port := u.Port(); port != "" {
			targetHost = net.JoinHostPort(host, port)
		}
		verURL := u.Scheme + "://" + targetHost + "/json/version"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", verURL, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var info struct {
			WS string `json:"webSocketDebuggerUrl"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&info); err != nil || info.WS == "" {
			return nil, errors.New("empty webSocketDebuggerUrl")
		}
		wsu, err := url.Parse(info.WS)
		if err != nil {
			return nil, err
		}
		wsu.Host = targetHost
		wsURL = wsu.String()
	}
	b := rod.New().ControlURL(wsURL)
	if err := b.Connect(); err != nil {
		return nil, err
	}
	return b, nil
}

func harvestRecaptchaLocked() (string, error) {
	if recaptchaPage != nil {
		needRecycle := recaptchaCount >= maxHarvestsBeforeReset || (!pageBornAt.IsZero() && time.Since(pageBornAt) > 4*time.Hour)
		if !needRecycle {
			if info, e := recaptchaPage.Timeout(5 * time.Second).Info(); e == nil && info != nil {
				t0 := time.Now()
				tok, err := execRecaptcha(recaptchaPage)
				if err == nil {
					recaptchaCount++
					logf("reCAPTCHA 热生成成功(%.2fs,第 %d 次)", time.Since(t0).Seconds(), recaptchaCount)
					return tok, nil
				}
				logf("常驻标签页调用失败(%.1fs),准备重建标签页: %v", time.Since(t0).Seconds(), err)
			}
		}
	}

	resetRecaptchaLocked()

	tBoot := time.Now()
	var b *rod.Browser
	var cleanup func()
	var dir string
	var externalCDP bool

	if extB, err := connectExternalCDP(); err == nil {
		b = extB
		cleanup = func() {} // 外部共享浏览器只关标签页,不发 Browser.close!
		externalCDP = true
	} else {
		if os.Getenv("RECAPTCHA_CDP_URL") != "" {
			logf("[recaptcha] 连接外部 CDP 失败(%v),回退本地浏览器", err)
		}
		if !hasBrowser && !downloadBrowser() {
			return "", errors.New("未找到可用浏览器")
		}
		headed := shouldUseHeadedBrowser()
		b, cleanup, dir, err = openRecaptchaBrowser(headed)
		if err != nil {
			return "", err
		}
	}

	harvestPages := []string{"https://fish.audio/robots.txt", "https://fish.audio/auth/"}
	var steadyPage *rod.Page
	var tok string
	var lastErr error

	for i, u := range harvestPages {
		// 严禁对 Browser 套用短时 Timeout/Context,否则 Browser 底层 CDP 会话在超时到期后会被自动取消!
		rawPage, err := b.Page(proto.TargetCreateTarget{URL: "about:blank"})
		if err != nil {
			lastErr = fmt.Errorf("创建标签页失败(%s): %w", u, err)
			continue
		}
		if !externalCDP {
			normalizeUA(rawPage)
		}
		injectPageDefaults(rawPage)

		if err := rawPage.Timeout(25 * time.Second).Navigate(u); err != nil {
			lastErr = fmt.Errorf("导航失败(%s): %w", u, err)
			_ = rawPage.Close()
			continue
		}
		if _, err := rawPage.Timeout(15 * time.Second).Element("body"); err != nil {
			lastErr = fmt.Errorf("页面加载失败(%s): %w", u, err)
			_ = rawPage.Close()
			continue
		}

		if i == 0 {
			mountMinimalHostDOM(rawPage)
		}

		tok, err = execRecaptcha(rawPage)
		if err != nil {
			lastErr = fmt.Errorf("初始化验证失败(%s): %w", u, err)
			_ = rawPage.Close()
			continue
		}

		steadyPage = rawPage
		meta, _ := activeSessionMeta.Load().(webSessionMeta)
		logf("[recaptcha] 常驻标签页就绪:%s (externalCDP=%v, beaconLen=%d, 耗时 %.2fs)", u, externalCDP, len(meta.beacon), time.Since(tBoot).Seconds())
		break
	}

	if steadyPage == nil {
		cleanup()
		return "", lastErr
	}

	kill := func() {
		_ = steadyPage.Close()
		cleanup()
		if dir != "" && dir != recaptchaDir {
			_ = os.RemoveAll(dir)
		}
	}
	recaptchaPage = steadyPage
	recaptchaKill = kill
	recaptchaCount = 1
	pageBornAt = time.Now()
	return tok, nil
}

func openRecaptchaBrowser(headed bool) (b *rod.Browser, cleanup func(), dir string, err error) {
	if b, cleanup, err = newBrowser(recaptchaDir, !headed); err == nil {
		return b, cleanup, recaptchaDir, nil
	}
	firstErr := err
	for _, lockName := range []string{"SingletonLock", "SingletonCookie", "SingletonSocket"} {
		_ = os.Remove(filepath.Join(recaptchaDir, lockName))
	}
	if b, cleanup, err = newBrowser(recaptchaDir, !headed); err == nil {
		return b, cleanup, recaptchaDir, nil
	}
	_ = os.RemoveAll(recaptchaDir)
	if b, cleanup, err = newBrowser(recaptchaDir, !headed); err == nil {
		return b, cleanup, recaptchaDir, nil
	}
	tmp, terr := os.MkdirTemp("", "fish-recaptcha-")
	if terr != nil {
		return nil, nil, "", firstErr
	}
	if b, cleanup, err = newBrowser(tmp, !headed); err != nil {
		_ = os.RemoveAll(tmp)
		return nil, nil, "", err
	}
	return b, cleanup, tmp, nil
}

func normalizeUA(page *rod.Page) {
	v, err := proto.BrowserGetVersion{}.Call(page)
	if err != nil || v == nil {
		return
	}
	raw := cmp.Or(v.UserAgent, browserUA)
	ua := strings.ReplaceAll(raw, "HeadlessChrome/", "Chrome/")
	if !strings.Contains(ua, "Mozilla/5.0") {
		ua = browserUA
	}
	_ = proto.EmulationSetUserAgentOverride{
		UserAgent:      ua,
		AcceptLanguage: "en-US,en;q=0.9,zh-CN;q=0.8,ja;q=0.7",
	}.Call(page)
}

func injectPageDefaults(page *rod.Page) {
	_, _ = proto.PageAddScriptToEvaluateOnNewDocument{
		Source: `(() => {
			try {
				Object.defineProperty(navigator, 'webdriver', { get: () => undefined });
				if (!window.chrome) { window.chrome = { runtime: {}, app: {} }; }
			} catch (_) {}
		})();`,
	}.Call(page)
}

func mountMinimalHostDOM(page *rod.Page) {
	_, _ = page.Timeout(12 * time.Second).Eval(fmt.Sprintf(`async () => {
		document.head.innerHTML = '<meta charset="utf-8"><title>Fish Audio</title>';
		document.body.innerHTML = '<main style="padding:24px"><h1>Fish Audio Studio</h1></main>';
		await new Promise(r => {
			const img = new Image();
			const t = setTimeout(r, 6000);
			img.onload = () => { clearTimeout(t); r(); };
			img.onerror = () => { clearTimeout(t); r(); };
			img.src = %q;
		});
		const s = document.createElement('script');
		s.src = 'https://www.recaptcha.net/recaptcha/enterprise.js?render=%s';
		s.async = true;
		s.defer = true;
		document.head.appendChild(s);
	}`, edgeBeaconURL, recaptchaSitekey))
}

func dispatchPointerMove(page *rod.Page) {
	baseX := 260.0 + float64(rand.IntN(360))
	baseY := 180.0 + float64(rand.IntN(260))
	for step := range 2 {
		_ = proto.InputDispatchMouseEvent{
			Type: proto.InputDispatchMouseEventTypeMouseMoved,
			X:    baseX + float64(step*15+rand.IntN(8)),
			Y:    baseY + float64(step*10+rand.IntN(6)),
		}.Call(page)
	}
}

// collectBrowserCookies 通过 CDP Network.getCookies 获取 .fish.audio 全量 Cookie(包括 HttpOnly / 跨子域 Cookie)。
func collectBrowserCookies(page *rod.Page) (cookieHeader, beacon string) {
	res, err := (proto.NetworkGetCookies{Urls: []string{"https://fish.audio/", "https://api.fish.audio/"}}).Call(page)
	if err != nil || res == nil {
		return "", ""
	}
	parts := make([]string, 0, len(res.Cookies))
	for _, c := range res.Cookies {
		if c.Name == "" || c.Value == "" {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
		if c.Name == "_fa_b" {
			beacon = c.Value
		}
	}
	return strings.Join(parts, "; "), beacon
}

func execRecaptcha(page *rod.Page) (string, error) {
	loaded, err := page.Timeout(8 * time.Second).Eval(`() => !!(window.grecaptcha && window.grecaptcha.enterprise && typeof window.grecaptcha.enterprise.execute === 'function')`)
	if err != nil {
		return "", fmt.Errorf("检查页面状态失败: %w", err)
	}
	if !loaded.Value.Bool() {
		_, err := page.Timeout(45 * time.Second).Eval(fmt.Sprintf(`async () => {
			const KEY = %q;
			if (![...document.scripts].some(s => (s.src || '').includes('recaptcha/enterprise.js'))) {
				const s = document.createElement('script');
				s.src = 'https://www.recaptcha.net/recaptcha/enterprise.js?render=' + KEY;
				s.async = true;
				document.head.appendChild(s);
			}
			for (let i = 0; i < 180; i++) {
				const e = window.grecaptcha && window.grecaptcha.enterprise;
				if (e && typeof e.ready === 'function' && typeof e.execute === 'function') break;
				await new Promise(r => setTimeout(r, 200));
			}
			if (!window.grecaptcha || !window.grecaptcha.enterprise || typeof window.grecaptcha.enterprise.execute !== 'function') {
				throw new Error('enterprise API 加载超时');
			}
			await new Promise(res => window.grecaptcha.enterprise.ready(res));
		}`, recaptchaSitekey))
		if err != nil {
			return "", fmt.Errorf("加载验证组件失败: %w", err)
		}
	}

	dispatchPointerMove(page)

	res, err := page.Timeout(30 * time.Second).Eval(fmt.Sprintf(`async () => {
		const KEY = %q;
		await new Promise(res => window.grecaptcha.enterprise.ready(res));
		const tok = await window.grecaptcha.enterprise.execute(KEY, { action: %q });
		return {
			tok: tok || '',
			ua: navigator.userAgent || '',
			docCookie: document.cookie || '',
		};
	}`, recaptchaSitekey, recaptchaAction))
	if err != nil {
		return "", fmt.Errorf("执行验证失败: %w", err)
	}
	token := res.Value.Get("tok").Str()
	if token == "" {
		return "", errors.New("返回了空凭证")
	}

	cdpCookie, beacon := collectBrowserCookies(page)
	if beacon == "" {
		beacon = ensureEdgeBeacon()
	}
	cookie := cmp.Or(cdpCookie, res.Value.Get("docCookie").Str())
	ua := res.Value.Get("ua").Str()
	if ua != "" {
		activeSessionMeta.Store(webSessionMeta{
			ua:     ua,
			cookie: cookie,
			beacon: beacon,
		})
	}
	return token, nil
}

func resetRecaptchaLocked() {
	if recaptchaKill != nil {
		recaptchaKill()
		recaptchaKill = nil
	}
	recaptchaPage = nil
	recaptchaCount = 0
}

func Warmup() {
	go func() { _ = ensureEdgeBeacon() }()
	if os.Getenv("RECAPTCHA_CDP_URL") == "" && !hasBrowser && !downloadBrowser() {
		return
	}
	go func() {
		time.Sleep(400 * time.Millisecond)
		t0 := time.Now()
		tok, err := harvestOneSync(false)
		if err != nil {
			logf("[recaptcha] 启动预热未完成(首个请求自动重试): %v", err)
			return
		}
		pushTokenToPool(tok)
		logf("[recaptcha] 启动预热完成(%.2fs),热备池首枚凭证已就绪,开始补第 2 枚", time.Since(t0).Seconds())
		triggerAsyncRefill()
	}()
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			alwaysWarm := os.Getenv("RECAPTCHA_KEEPWARM") == "1"
			lastAct := lastTTSActivity.Load()
			inActiveWindow := lastAct > 0 && time.Since(time.Unix(lastAct, 0)) < activeKeepWarmWindow
			if !alwaysWarm && !inActiveWindow {
				continue
			}
			if poolValidCount(recaptchaTTL()) < tokenPoolTargetSize {
				triggerAsyncRefill()
			}
		}
	}()
}
