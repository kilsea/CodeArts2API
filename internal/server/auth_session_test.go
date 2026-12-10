package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codearts2api/internal/store"
)

// postSettingsWithCookie 以某个会话身份提交设置（走真实的 handler，
// 这样「改密码 → 会话失效」的联动路径才会被真正执行到）。
func postSettingsWithCookie(t *testing.T, s *Server, token, body string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/settings", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:5555"
	req.Host = "127.0.0.1:10087"
	req.Header.Set("Origin", "http://127.0.0.1:10087")
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: token})
	rec := httptest.NewRecorder()
	s.withAdminAuth(s.handleAdminSettings)(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("设置状态码 = %d，body = %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	return out
}

// mustReadFile 读取文件内容，失败即终止用例。
func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", path, err)
	}
	return raw
}

// TestAdminAuthInfoAnswersBeforeLogin 是这次「显示无需密码但仍要输密码」的回归守卫。
//
// 回归背景：serverHasPw 只在 /admin/api/state 的响应里更新，而未登录时
// 该接口返回 401 —— 响应体到不了前端，锁图标就永远停在初始值「无需密码」，
// 跟紧接着的「会话失效，请输入管理密码」自相矛盾。
// 因此必须有一个**不需要鉴权**的接口能如实报告这三种状态。
func TestAdminAuthInfoAnswersBeforeLogin(t *testing.T) {
	s := newTestServer(t, 0, 1)

	// 场景一：设了密码、未登录 —— 这是 254 上实际踩到的组合。
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "s3cret" })
	info := authInfo(t, s, "127.0.0.1:5555", "")
	if info["admin_password_set"] != true {
		t.Error("设了密码却报告 admin_password_set=false —— 这正是那个 bug 的表现")
	}
	if info["authed"] != false {
		t.Error("未登录却报告 authed=true")
	}

	// 带上有效 cookie 后应报告已登录。
	token := s.Store.AddAdminSession()
	info = authInfo(t, s, "203.0.113.7:5555", token)
	if info["authed"] != true {
		t.Error("带有效会话 cookie 却报告 authed=false")
	}

	// 场景二：没设密码 + 本机直连 —— 真的不需要密码。
	s2 := newTestServer(t, 0, 1)
	info = authInfo(t, s2, "127.0.0.1:5555", "")
	if info["admin_password_set"] != false {
		t.Error("没设密码却报告 admin_password_set=true")
	}
	if info["local_direct"] != true || info["authed"] != true {
		t.Errorf("本机直连 + 无密码应可直接访问，实际 %v", info)
	}

	// 场景三：没设密码 + 非本机直连 —— 会被 403 挡住，页面必须能说清原因。
	info = authInfo(t, s2, "203.0.113.7:5555", "")
	if info["local_direct"] != false || info["authed"] != false {
		t.Errorf("非本机直连不应报告可访问，实际 %v", info)
	}
}

// authInfo 调一次 /admin/api/authinfo 并解析响应。
func authInfo(t *testing.T, s *Server, addr, token string) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/admin/api/authinfo", nil)
	r.RemoteAddr = addr
	r.Host = "127.0.0.1:10087"
	if token != "" {
		r.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: token})
	}
	rec := httptest.NewRecorder()
	s.handleAdminAuthInfo(rec, r)
	// 这个接口必须永远可答：未登录时也得是 200，否则前端又拿不到状态。
	if rec.Code != http.StatusOK {
		t.Fatalf("authinfo 状态码 = %d，期望 200", rec.Code)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	return out
}

// TestAdminAuthInfoLeaksNothing 只能回答布尔状态，不得带出账号、密钥等业务数据。
func TestAdminAuthInfoLeaksNothing(t *testing.T) {
	s := newTestServer(t, 1, 1)
	s.Store.AddKey("k1")
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "s3cret" })

	info := authInfo(t, s, "203.0.113.7:5555", "")
	for _, banned := range []string{"accounts", "keys", "settings", "access_key", "admin_password"} {
		if _, ok := info[banned]; ok {
			t.Errorf("authinfo 泄露了 %q —— 它是免鉴权接口，只能回答布尔状态", banned)
		}
	}
}

// loginRequest 构造一个带同源 Origin 的登录请求。
//
// Origin 与 Host 一致，否则会被 adminSameOrigin 当作跨站请求拒掉 ——
// 这条校验本身有单独的用例覆盖。
func loginRequest(addr, password string) *http.Request {
	body, _ := json.Marshal(map[string]string{"password": password})
	r := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(string(body)))
	r.RemoteAddr = addr
	r.Host = "127.0.0.1:10087"
	r.Header.Set("Origin", "http://127.0.0.1:10087")
	r.Header.Set("Content-Type", "application/json")
	return r
}

// sessionCookieOf 从响应里取出会话 cookie。
func sessionCookieOf(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == adminSessionCookie {
			return c
		}
	}
	return nil
}

// requestWithCookie 构造一个携带会话 cookie 的管理接口请求。
func requestWithCookie(addr, token string) *http.Request {
	r := adminRequest(addr, nil)
	r.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: token})
	return r
}

// TestAdminLoginIssuesPersistentSession 覆盖这次修复的主线：
// 登录后拿到的 cookie 能在**新一次请求**（等价于关掉浏览器再回来）里
// 直接通过鉴权，不需要再次提供密码。
func TestAdminLoginIssuesPersistentSession(t *testing.T) {
	s := newTestServer(t, 0, 1)
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "s3cret" })

	// 登录：用密码换 cookie。
	rec := httptest.NewRecorder()
	s.handleAdminLogin(rec, loginRequest("203.0.113.7:5555", "s3cret"))
	if rec.Code != http.StatusOK {
		t.Fatalf("登录状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}
	c := sessionCookieOf(t, rec)
	if c == nil {
		t.Fatal("登录响应没有下发会话 cookie")
	}
	if c.Value == "" || c.Value == "s3cret" {
		t.Fatalf("cookie 值不应为空或等于密码：%q", c.Value)
	}
	// 令牌必须不可被脚本读取、不可跨站携带、只发给管理接口。
	if !c.HttpOnly {
		t.Error("会话 cookie 必须是 HttpOnly（否则 XSS 能直接偷走管理权限）")
	}
	if c.SameSite != http.SameSiteStrictMode {
		t.Errorf("SameSite = %v，期望 Strict", c.SameSite)
	}
	if c.Path != "/admin" {
		t.Errorf("cookie Path = %q，期望 /admin（不该发给 /v1/*）", c.Path)
	}

	// 新请求只带 cookie、不带密码，也必须放行。
	h := s.withAdminAuth(okHandler())
	rec = httptest.NewRecorder()
	h(rec, requestWithCookie("203.0.113.7:5555", c.Value))
	if rec.Code != http.StatusOK {
		t.Errorf("仅带会话 cookie 的状态码 = %d，期望 200（这正是「关掉再回来要重输」的回归点）", rec.Code)
	}
}

// TestAdminSessionSurvivesRestart 会话必须落盘：进程重启（升级 / 崩溃）
// 之后仍然有效，否则「关了会话」只是被换成了「重启了服务」。
func TestAdminSessionSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.UpdateSettings(func(s *store.Settings) { s.AdminPassword = "s3cret" })
	token := st.AddAdminSession()
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// 重新打开状态文件，模拟一次重启。
	st2, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st2.Close)
	if !st2.ValidAdminSession(token) {
		t.Error("重启后会话失效：会话没有被持久化")
	}
	// 磁盘上不能出现明文令牌。
	raw := mustReadFile(t, path)
	if strings.Contains(string(raw), token) {
		t.Error("状态文件里出现了明文会话令牌（应只存 SHA-256 摘要）")
	}
}

// TestAdminSessionInvalidatedByPasswordChange 改密码必须让所有旧会话立刻作废。
func TestAdminSessionInvalidatedByPasswordChange(t *testing.T) {
	s := newTestServer(t, 0, 1)
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "old" })
	token := s.Store.AddAdminSession()

	h := s.withAdminAuth(okHandler())
	rec := httptest.NewRecorder()
	h(rec, requestWithCookie("203.0.113.7:5555", token))
	if rec.Code != http.StatusOK {
		t.Fatalf("改密码前 cookie 应放行，状态码 = %d", rec.Code)
	}

	// 通过设置接口改密码（走真实的失效路径，而不是直接清表）。
	postSettingsWithCookie(t, s, token, `{"admin_password":"brand-new"}`)

	rec = httptest.NewRecorder()
	h(rec, requestWithCookie("203.0.113.7:5555", token))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("改密码后旧 cookie 状态码 = %d，期望 401", rec.Code)
	}
}

// TestAdminSessionRejectedWhenPasswordCleared 清除密码后旧 cookie 不该再有特权。
func TestAdminSessionRejectedWhenPasswordCleared(t *testing.T) {
	s := newTestServer(t, 0, 1)
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "old" })
	token := s.Store.AddAdminSession()

	postSettingsWithCookie(t, s, token, `{"clear_admin_password":true}`)
	if s.Store.HasAdminSession() {
		t.Error("清除密码后仍残留会话")
	}
	if s.Store.ValidAdminSession(token) {
		t.Error("清除密码后旧令牌仍然有效")
	}
}

// TestAdminLoginRejectsWrongPassword 错误密码不得签发会话。
func TestAdminLoginRejectsWrongPassword(t *testing.T) {
	s := newTestServer(t, 0, 1)
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "s3cret" })

	rec := httptest.NewRecorder()
	s.handleAdminLogin(rec, loginRequest("127.0.0.1:5555", "nope"))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("错误密码状态码 = %d，期望 401", rec.Code)
	}
	if c := sessionCookieOf(t, rec); c != nil && c.Value != "" {
		t.Error("错误密码竟签发了会话 cookie")
	}
	if s.Store.HasAdminSession() {
		t.Error("错误密码写入了会话记录")
	}
}

// TestAdminLoginRejectsCrossSite 登录接口必须做同源校验：
// 否则任意站点都能替用户登录（或者探测密码是否正确）。
func TestAdminLoginRejectsCrossSite(t *testing.T) {
	s := newTestServer(t, 0, 1)
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "s3cret" })

	r := loginRequest("127.0.0.1:5555", "s3cret")
	r.Header.Set("Origin", "http://evil.example")
	rec := httptest.NewRecorder()
	s.handleAdminLogin(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Errorf("跨站登录状态码 = %d，期望 403", rec.Code)
	}
	if s.Store.HasAdminSession() {
		t.Error("跨站请求竟然建立了会话")
	}
}

// TestAdminLogoutDropsOnlyCurrentSession 退出登录只作废当前那枚 cookie。
func TestAdminLogoutDropsOnlyCurrentSession(t *testing.T) {
	s := newTestServer(t, 0, 1)
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "s3cret" })
	mine := s.Store.AddAdminSession()
	other := s.Store.AddAdminSession()

	r := httptest.NewRequest(http.MethodPost, "/admin/api/logout", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	r.Host = "127.0.0.1:10087"
	r.Header.Set("Origin", "http://127.0.0.1:10087")
	r.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: mine})

	rec := httptest.NewRecorder()
	s.handleAdminLogout(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("退出状态码 = %d，期望 200", rec.Code)
	}
	if s.Store.ValidAdminSession(mine) {
		t.Error("退出后当前会话仍然有效")
	}
	if !s.Store.ValidAdminSession(other) {
		t.Error("退出登录错误地作废了别的浏览器的会话")
	}
	// 响应要让浏览器丢弃 cookie。
	if c := sessionCookieOf(t, rec); c == nil || c.MaxAge >= 0 {
		t.Error("退出响应没有清除会话 cookie")
	}
}

// TestAdminSessionNotUsedForV1 会话 cookie 只对 /admin 生效，不能用来调 /v1。
func TestAdminSessionNotUsedForV1(t *testing.T) {
	s := newTestServer(t, 0, 1)
	s.Store.AddKey("k1")
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "s3cret" })
	token := s.Store.AddAdminSession()

	r := requestWithCookie("127.0.0.1:5555", token)
	rec := httptest.NewRecorder()
	s.withAuth(okHandler())(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("/v1 带管理会话 cookie 的状态码 = %d，期望 401（会话不该替代 API 密钥）", rec.Code)
	}
}
