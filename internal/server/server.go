// Package server 暴露 OpenAI 兼容的 HTTP 接口。
package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codearts2api/internal/apierr"
	"codearts2api/internal/codearts"
	"codearts2api/internal/ratelimit"
	"codearts2api/internal/registry"
	"codearts2api/internal/store"
	"codearts2api/internal/websearch"
)

// Server 是网关 HTTP 服务。
type Server struct {
	Store  *store.Store
	Up     *codearts.Client
	Cred   *codearts.Manager
	Reg    *registry.Registry
	Logins *codearts.LoginManager
	// Limits 是按 API 密钥的自我保护限流（QPS + 在飞并发）。
	Limits *ratelimit.Limiter

	// 上游模型清单 / 额度的内存缓存
	cache *modelCache

	// probeMu 保证同一时刻只有一个模型测活任务在跑。
	//
	// 每次探测都是一次真实上游请求（真实扣积分），两个并发的全量探测不仅成本翻倍，
	// 还会把单账号 3 个并发会话的上限打满，测出假「不可用」。
	probeMu sync.Mutex

	// 积分额度缓存：额度查询是真实上游请求，切页签 / 连续刷新时没必要每次都打。
	creditMu    sync.Mutex
	creditCache map[string]creditCacheEntry

	// dumps 是可选请求采样器（CODEARTS_DUMP_SAMPLE 控制，默认关闭）。
	// nil 表示关闭 —— 默认行为仍然是「不记录任何对话正文」。
	dumps *Dumper

	// respOnce / respStore 是 Responses API 的内存响应存储（store /
	// previous_response_id）。惰性初始化：测试会直接构造 &Server{}。
	respOnce  sync.Once
	respStore *responseStore

	// 联网搜索服务按配置指纹热更新（见 websearch.go）。
	searchMu  sync.Mutex
	searchSvc *websearch.Service
	searchFP  string

	// modelSyncEvery 是定时同步模型清单的间隔（秒），仅用于控制台展示；
	// 0 表示关闭周期性同步。atomic 是因为状态接口可能在任意时刻被请求。
	modelSyncEvery atomic.Int64
}

// New 构造服务。
func New(st *store.Store) *Server {
	up := codearts.NewClient()
	s := &Server{Store: st, Up: up, Reg: registry.New(), cache: newModelCache()}
	s.Cred = codearts.NewManager(up)
	// 凭据解析拿到的是账号快照，所以续期 / 跟随 IDE 得到的新会话必须显式写回 store，
	// 否则只对那一次请求生效（IDE 关闭后就再也拿不到）。
	s.Cred.Persist = func(a *codearts.Account) error {
		st.SetAccountSession(a.ID, a.Session)
		return st.Save()
	}
	s.Cred.Logf = log.Printf
	s.Logins = codearts.NewLoginManager(up)
	s.Limits = ratelimit.New(rateLimitConfig(st.Settings()), nil)

	// 模型能力矩阵：启动时从状态文件恢复（跨进程的事实），
	// 之后每次变更（请求路径观测到 / 测活探测到）都回写落盘。
	// 注意先 Apply 再 SetPersist：恢复过程不应该反过来触发一次落盘。
	s.Reg.ApplyCapabilities(st.Capabilities())
	s.Reg.SetPersist(func(id string, c registry.Capability) {
		st.SetCapability(id, c)
	})

	// 请求采样：默认关闭。开启时采样文件放在状态文件同目录下的 samples/。
	s.dumps = NewDumper(filepath.Dir(st.Path()))
	// 持久化设置优先于环境变量的初始值（环境变量只决定启动默认）。
	s.ApplyDebug()
	return s
}

// ApplyDebug 把设置里的调试采样开关同步到采样器（热更新）。
//
// 环境变量 CODEARTS_DUMP_SAMPLE 只影响启动初始值；运行期间以控制台为准，
// 否则「页面上关了却还在写」会让人以为开关坏了。
func (s *Server) ApplyDebug() {
	st := s.Store.Settings()
	s.dumps.SetSampleRate(st.DebugCaptureSample)
	s.dumps.SetEnabled(st.DebugCapture)
}

// Handler 返回完整路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// 探活
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("pong"))
	})
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/healthz", s.handleHealth)

	// 推理（鉴权在前，限流在后：限流器只看到已通过鉴权的密钥）
	mux.HandleFunc("/v1/models", s.withAuth(s.withRateLimit(errOpenAI, s.handleModels)))
	mux.HandleFunc("/v1/chat/completions", s.withAuth(s.withRateLimit(errOpenAI, s.handleChatCompletions)))
	mux.HandleFunc("/v1/messages", s.withAuth(s.withRateLimit(errAnthropic, s.handleAnthropicMessages)))
	mux.HandleFunc("/v1/messages/count_tokens", s.withAuth(s.withRateLimit(errAnthropic, s.handleAnthropicCountTokens)))
	// OpenAI Responses API（翻译到上游的 Chat Completions）
	mux.HandleFunc("/v1/responses", s.withAuth(s.withRateLimit(errOpenAI, s.handleResponses)))
	mux.HandleFunc("/v1/responses/input_tokens", s.withAuth(s.withRateLimit(errOpenAI, s.handleResponsesInputTokens)))
	// /v1/search 是网关自己实现的联网检索（Tavily 形状），与上游无关。
	mux.HandleFunc("/v1/search", s.withAuth(s.withRateLimit(errOpenAI, s.handleSearch)))
	mux.HandleFunc("/v1/responses/{id}", s.withAuth(s.withRateLimit(errOpenAI, s.handleResponsesByID)))
	mux.HandleFunc("/v1/responses/{id}/input_items", s.withAuth(s.withRateLimit(errOpenAI, s.handleResponsesInputItems)))

	// 控制台 API（统一走管理鉴权 + 同源校验）
	//
	// login / logout 不套 withAdminAuth：login 是「换取会话」的入口，
	// 要求先有会话就成了死循环；logout 必须能在会话已失效时工作。
	// 两者各自做同源校验，避免跨站替用户登录 / 登出。
	mux.HandleFunc("/admin/api/login", s.handleAdminLogin)
	mux.HandleFunc("/admin/api/logout", s.handleAdminLogout)
	// authinfo 也不套 withAdminAuth：它存在的目的就是让**尚未登录**的页面
	// 能诚实地知道自己处于什么状态（有没有设密码、本机直连是否生效、
	// cookie 是否还有效）。只回答这几个布尔值，不泄露任何业务数据。
	mux.HandleFunc("/admin/api/authinfo", s.handleAdminAuthInfo)
	mux.HandleFunc("/admin/api/state", s.withAdminAuth(s.handleAdminState))
	mux.HandleFunc("/admin/api/accounts", s.withAdminAuth(s.handleAdminAccounts))
	mux.HandleFunc("/admin/api/keys", s.withAdminAuth(s.handleAdminKeys))
	mux.HandleFunc("/admin/api/logs", s.withAdminAuth(s.handleAdminLogs))
	mux.HandleFunc("/admin/api/usage", s.withAdminAuth(s.handleAdminUsage))
	mux.HandleFunc("/admin/api/samples", s.withAdminAuth(s.handleAdminSamples))
	mux.HandleFunc("/admin/api/samples/{rid}", s.withAdminAuth(s.handleAdminSampleDetail))
	mux.HandleFunc("/admin/api/stats", s.withAdminAuth(s.handleAdminStats))
	mux.HandleFunc("/admin/api/settings", s.withAdminAuth(s.handleAdminSettings))
	mux.HandleFunc("/admin/api/checkin", s.withAdminAuth(s.handleAdminCheckin))
	mux.HandleFunc("/admin/api/credits", s.withAdminAuth(s.handleAdminCredits))
	mux.HandleFunc("/admin/api/websearch/test", s.withAdminAuth(s.handleAdminWebSearchTest))
	mux.HandleFunc("/admin/api/models/probe", s.withAdminAuth(s.handleAdminModelProbe))
	mux.HandleFunc("/admin/api/models/refresh", s.withAdminAuth(s.handleAdminRefreshModels))
	mux.HandleFunc("/admin/api/claim", s.withAdminAuth(s.handleAdminClaim))
	mux.HandleFunc("/admin/api/welfare", s.withAdminAuth(s.handleAdminWelfare))
	mux.HandleFunc("/admin/api/invite", s.withAdminAuth(s.handleAdminInvite))
	mux.HandleFunc("/admin/api/login/start", s.withAdminAuth(s.handleAdminLoginStart))
	mux.HandleFunc("/admin/api/login/poll", s.withAdminAuth(s.handleAdminLoginPoll))
	mux.HandleFunc("/admin/api/login/callback", s.withAdminAuth(s.handleAdminLoginCallback))
	mux.HandleFunc("/admin/api/login/cancel", s.withAdminAuth(s.handleAdminLoginCancel))
	// 失败请求重放（按 X-Request-Id 取采样，见 dump.go / replay.go）。
	mux.HandleFunc(replayPrefix, s.withAdminAuth(s.handleAdminReplay))

	// 运行指标（Prometheus 文本格式，与管理接口同一套鉴权）
	mux.HandleFunc("/metrics", s.withAdminAuth(s.handleMetrics))

	// 控制台静态资源（内嵌，同源）
	mux.HandleFunc("/console.css", serveConsoleCSS)
	mux.HandleFunc("/console.js", serveConsoleJS)

	mux.HandleFunc("/", s.handleRoot)

	// 请求关联 id 放在最外层：连 CORS 预检失败、路由 404 的响应也带 X-Request-Id。
	return s.withRequestID(s.withCORS(mux))
}

// withCORS 处理跨域。
//
// 默认只放行**同源**请求（即控制台自己的页面）；需要别的来源时在设置里
// 显式列出（逗号分隔）。不提供通配符。
func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowed := s.corsOrigin(r)
		writeCORSHeaders(w, allowed)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeCORSHeaders 仅在来源通过校验时写入跨域响应头。
func writeCORSHeaders(w http.ResponseWriter, allowed string) {
	if allowed == "" || hasWildcard(allowed) {
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", allowed)
	h.Set("Vary", "Origin")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, x-api-key, anthropic-version, x-admin-password")
	h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
}

// corsOrigin 返回应当回给浏览器的 Allow-Origin 值，空串表示不放行。
//
// 默认只放行**同源**：以前默认放行 localhost / 127.0.0.1 / [::1] 的任意端口，
// 等于让本机随便一个 Web 服务都能读到 /admin/api/* 的响应（含导出登录态）。
// 需要跨来源时在设置里显式列出。
func (s *Server) corsOrigin(r *http.Request) string {
	raw := r.Header.Get("Origin")
	if raw == "" || raw == "null" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	if cfg := strings.TrimSpace(s.Store.Settings().CORSOrigin); cfg != "" {
		for _, entry := range strings.Split(cfg, ",") {
			entry = strings.TrimSpace(entry)
			if entry != "" && !hasWildcard(entry) && strings.EqualFold(entry, raw) {
				return entry
			}
		}
		return ""
	}
	// 同源（浏览器对同源 POST 也会带 Origin）：回显即可
	if strings.EqualFold(u.Host, r.Host) {
		return raw
	}
	return ""
}

// hasWildcard 报告字符串是否含通配符字符。
func hasWildcard(s string) bool { return strings.IndexByte(s, '*') >= 0 }

// isLoopbackHost 判断主机名是否为本机环回地址。
func isLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// IsLoopbackHost 供启动时判断监听范围（是否只监听本机）。
func IsLoopbackHost(host string) bool { return isLoopbackHost(host) }

// withAuth 校验 Bearer 密钥。
//
// 未签发任何密钥时，为首次使用的便利允许匿名调用 —— 但**仅限本机直连**。
// 否则一旦把监听地址设成 0.0.0.0（Dockerfile 的默认 CMD 就是），
// 任何人都能白嫖账号额度。需要对外匿名开放时，在设置里显式打开
// 「允许匿名调用」（allow_anonymous）。
func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.Store.HasKeys() {
			if s.Store.Settings().AllowAnonymous || s.localDirect(r) {
				next(w, r)
				return
			}
			writeErr(w, http.StatusUnauthorized,
				"尚未签发 API 密钥：请先在控制台创建密钥；若确实需要匿名开放，"+
					"请在设置里打开「允许匿名调用」。",
				"invalid_request_error")
			return
		}
		key := extractKey(r)
		if key == "" {
			writeErr(w, http.StatusUnauthorized, "缺少 API 密钥", "invalid_request_error")
			return
		}
		if !s.Store.ValidKey(key) {
			writeErr(w, http.StatusUnauthorized, "API 密钥无效或已停用", "invalid_request_error")
			return
		}
		next(w, r)
	}
}

// errStyle 决定错误响应用哪套协议的结构。
//
// 两套协议的 HTTP 状态码与语义一致，但错误体的 JSON 形状不同：
// OpenAI 是 {"error":{...}}，Anthropic 是 {"type":"error","error":{...}}。
type errStyle int

const (
	errOpenAI errStyle = iota
	errAnthropic
)

// anonymousLimitKey 是未签发密钥时所有匿名调用共用的限流桶。
const anonymousLimitKey = "\x00anonymous"

// withRateLimit 按 API 密钥做自我保护限流（QPS + 在飞并发）。
//
// 必须挂在 withAuth **之后**：限流器只看到已通过鉴权的密钥，桶的数量因此被
// 已签发密钥数封顶，不需要回收；未签发密钥时所有匿名调用共用一个桶。
//
// 拒绝发生在调用上游之前 —— 被限流的请求不消耗账号额度。
func (s *Server) withRateLimit(style errStyle, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := extractKey(r)
		if key == "" {
			key = anonymousLimitKey
		}
		release, retryAfter, ok := s.Limits.Acquire(key)
		if !ok {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(retryAfter)))
			writeAPIErr(w, style, &apierr.RateLimited{RetryAfter: retryAfter})
			return
		}
		defer release()
		next(w, r)
	}
}

// retryAfterSeconds 把等待时长转成 Retry-After 的秒数（向上取整、至少 1）。
func retryAfterSeconds(d time.Duration) int {
	secs := int(math.Ceil(d.Seconds()))
	if secs < 1 {
		secs = 1
	}
	return secs
}

// writeAPIErr 按指定协议风格写出错误。
//
// 状态码、error.type 与规范错误码一律由 apierr.From 决定 —— 这里只选形状，不选语义。
func writeAPIErr(w http.ResponseWriter, style errStyle, err error) {
	e := apierr.From(err)
	if style == errAnthropic {
		writeAnthropicAPIErr(w, e, err.Error())
		return
	}
	writeOpenAIErr(w, e.Status, e, err.Error())
}

// rateLimitConfig 把设置转换为限流参数。
func rateLimitConfig(st store.Settings) ratelimit.Config {
	return ratelimit.Config{
		Enabled:     st.RateLimitEnabled,
		QPS:         st.RateLimitQPS,
		Burst:       st.RateLimitBurst,
		Concurrency: st.RateLimitConcurrency,
	}
}

// ApplyRateLimit 把设置里的限流参数同步到限流器（热更新）。
func (s *Server) ApplyRateLimit() {
	if s.Limits != nil {
		s.Limits.SetConfig(rateLimitConfig(s.Store.Settings()))
	}
}

// withAdminAuth 保护控制台接口。
//
// 鉴权策略（三选一，任一通过即可）：
//   - 已设置管理密码：`X-Admin-Password` / `Authorization: Bearer` 提供密码，
//     或携带登录时换到的会话 cookie（见 handleAdminLogin）；
//   - 未设置管理密码：仅允许**本机直连**（环回地址且未经代理转发）。
//
// 会话 cookie 的存在是为了解决「关掉会话就要重新输密码」：
// 明文密码绝不落盘（那是「导出完整登录态」的权限），但登录后由服务端
// 签发一个随机令牌（HttpOnly + SameSite=Strict），浏览器会自动带上。
// 令牌只以 SHA-256 摘要存进状态文件，改密码 / 退出登录即整体作废。
//
// 另外对写操作做同源校验，阻断跨站请求伪造。
func (s *Server) withAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 管理接口的响应一律不得缓存：`?reveal=` 会返回 API 密钥明文，
		// 状态接口包含账号与登录态摘要。GET + 200 的 JSON 在某些浏览器/
		// 中间代理上会被缓存，一个明文密钥就这么留在了磁盘里。
		h := w.Header()
		h.Set("Cache-Control", "no-store, no-cache, must-revalidate, private")
		h.Set("Pragma", "no-cache")

		if pw := s.Store.Settings().AdminPassword; pw != "" {
			// 会话 cookie 只在「密码仍然存在」时才有意义：
			// 密码被清除后，鉴权应退回本机直连兜底，不能让旧 cookie 继续放行。
			if !secureEqual(adminPasswordFrom(r), pw) && !s.validAdminSession(r) {
				writeErr(w, http.StatusUnauthorized, "管理密码缺失或错误", "invalid_request_error")
				return
			}
		} else if !s.localDirect(r) {
			writeErr(w, http.StatusForbidden,
				"未设置管理密码，管理接口仅允许本机直连访问（检测到代理转发或非环回地址）。"+
					"如通过反向代理 / 容器暴露，请在设置里配置管理密码。",
				"invalid_request_error")
			return
		}

		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			if !s.adminSameOrigin(r) {
				writeErr(w, http.StatusForbidden, "跨站请求被拒绝", "invalid_request_error")
				return
			}
		}
		next(w, r)
	}
}

// 控制台会话 cookie 的名字。
const adminSessionCookie = "codearts2api_session"

// validAdminSession 报告请求是否携带了有效的登录会话 cookie。
func (s *Server) validAdminSession(r *http.Request) bool {
	c, err := r.Cookie(adminSessionCookie)
	if err != nil {
		return false
	}
	return s.Store.ValidAdminSession(c.Value)
}

// setAdminSessionCookie 下发会话 cookie。
//
// 安全属性：
//   - HttpOnly：同源脚本读不到，XSS 也偷不走（明文密码同理绝不交出）；
//   - SameSite=Strict：跨站请求根本不带这个 cookie，配合 adminSameOrigin
//     等于两道 CSRF 防线；
//   - Path=/admin：只发给管理接口，`/v1/*` 的调用方看不到它；
//   - MaxAge < 0 表示会话级 cookie，但这里显式给一年：用户要的是
//     「关了浏览器回来还在」，会话级 cookie 一关浏览器就没了。
func setAdminSessionCookie(w http.ResponseWriter, token string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    token,
		Path:     "/admin",
		MaxAge:   365 * 24 * 3600,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
	})
}

// clearAdminSessionCookie 让浏览器立即丢弃会话 cookie。
func clearAdminSessionCookie(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    "",
		Path:     "/admin",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
	})
}

// requestIsSecure 报告请求是否经 HTTPS 到达（含反向代理转发的情况）。
//
// 决定 cookie 要不要带 Secure：在 http:// 页面上给 Secure cookie，
// 浏览器会直接丢掉 —— 那正是「登录了但还是要重输」的另一种成因。
func requestIsSecure(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// handleAdminLogin 用管理密码换取一枚会话 cookie。
//
// 这是「只输入一次密码」的入口：密码本身仍然只在内存里过一遍，
// 落盘的是令牌摘要。未设置管理密码时不签发（本机直连已经够用）。
func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	if !s.adminSameOrigin(r) {
		writeErr(w, http.StatusForbidden, "跨站请求被拒绝", "invalid_request_error")
		return
	}
	pw := s.Store.Settings().AdminPassword
	if pw == "" {
		writeErr(w, http.StatusBadRequest,
			"未设置管理密码：本机直连即可访问控制台，无需登录", "invalid_request_error")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体解析失败", "invalid_request_error")
		return
	}
	if !secureEqual(strings.TrimSpace(body.Password), pw) {
		writeErr(w, http.StatusUnauthorized, "管理密码错误", "invalid_request_error")
		return
	}
	token := s.Store.AddAdminSession()
	s.persist()
	setAdminSessionCookie(w, token, requestIsSecure(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleAdminLogout 作废当前会话（只影响这一枚 cookie）。
func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	if !s.adminSameOrigin(r) {
		writeErr(w, http.StatusForbidden, "跨站请求被拒绝", "invalid_request_error")
		return
	}
	if c, err := r.Cookie(adminSessionCookie); err == nil {
		if s.Store.DropAdminSession(c.Value) {
			s.persist()
		}
	}
	clearAdminSessionCookie(w, requestIsSecure(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleAdminAuthInfo 报告控制台的鉴权现状，供**未登录**的页面使用。
//
// 为什么需要它：控制台原本只在 /admin/api/state 的响应里拿到
// admin_password_set。可没登录时这个接口返回 401，那份响应根本到不了前端，
// 于是「是否设了密码」永远停在初始值 false，页面显示「无需密码」——
// 而实际上设了密码、只是没登录。这句话和紧接着的「会话失效，请输入密码」
// 自相矛盾，会让人以为鉴权坏了。
//
// 只回答布尔值，不含账号、密钥或任何业务数据，因此不需要鉴权。
func (s *Server) handleAdminAuthInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, private")
	hasPw := s.Store.Settings().AdminPassword != ""
	local := s.localDirect(r)
	// authed 的含义与 withAdminAuth 保持一致：会不会被放行。
	authed := false
	if hasPw {
		authed = s.validAdminSession(r)
	} else {
		authed = local
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"admin_password_set": hasPw,
		"local_direct":       local,
		"authed":             authed,
	})
}

// adminPasswordFrom 从请求头提取管理密码。
func adminPasswordFrom(r *http.Request) string {
	if v := r.Header.Get("X-Admin-Password"); v != "" {
		return v
	}
	if h := r.Header.Get("Authorization"); h != "" {
		if v, ok := strings.CutPrefix(h, "Bearer "); ok {
			return strings.TrimSpace(v)
		}
		return strings.TrimSpace(h)
	}
	return ""
}

// secureEqual 以恒定时间比较两个字符串（先哈希，避免长度泄露）。
func secureEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// adminSameOrigin 校验写操作来源：与请求 Host 同源，或命中显式 CORS 允许列表。
func (s *Server) adminSameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if cfg := strings.TrimSpace(s.Store.Settings().CORSOrigin); cfg != "" {
		for _, entry := range strings.Split(cfg, ",") {
			entry = strings.TrimSpace(entry)
			if entry != "" && !hasWildcard(entry) && strings.EqualFold(entry, origin) {
				return true
			}
		}
	}
	return false
}

// forwardingHeaders 是反向代理通常会加上的请求头。
//
// 只要出现其中之一，就说明调用方不是本机直连 —— RemoteAddr 是代理的地址。
var forwardingHeaders = []string{
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"X-Real-Ip",
	"X-Client-Ip",
	"True-Client-Ip",
	"Forwarded",
}

// viaProxy 报告请求是否经过反向代理。
func viaProxy(r *http.Request) bool {
	for _, h := range forwardingHeaders {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

// localDirect 报告请求是否来自「本机直连」。
//
// 管理接口在未设密码时、/v1 在未签发密钥时都靠它做兜底鉴权。
// 只看 RemoteAddr 是不够的：同机反向代理（nginx `proxy_pass 127.0.0.1:10087`）
// 会把**所有**公网请求的 RemoteAddr 变成 127.0.0.1，从而把管理接口
// （含导出完整登录态）暴露给公网。
func (s *Server) localDirect(r *http.Request) bool {
	return !viaProxy(r) && isLoopbackAddr(r.RemoteAddr)
}

// isLoopbackAddr 判断 TCP 远端地址是否为本机环回。
func isLoopbackAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// persist 保存状态文件，失败时记日志。
//
// 控制台各操作遍布 Save 调用，逐一处理错误会淹没业务逻辑；但**绝不能静默忽略** ——
// 状态文件里含 STS 凭据与 refresh_token，写失败（磁盘满 / 文件被占用）
// 意味着签到记录、密钥、设置会悄悄丢失。
func (s *Server) persist() {
	if err := s.Store.Save(); err != nil {
		log.Printf("保存状态文件失败: %v", err)
	}
}

// resolveOptions 把设置转换为凭据解析策略。
func (s *Server) resolveOptions() codearts.ResolveOptions {
	st := s.Store.Settings()
	ttl := time.Duration(st.LiveTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 10 * time.Second
	}
	return codearts.ResolveOptions{
		LiveTTL:      ttl,
		Margin:       5 * time.Minute,
		AllowRefresh: st.AutoRefresh,
		WriteBack:    st.WriteBackToIDE,
	}
}

// sanitizedSettings 返回可下发给前端的设置（管理密码不外泄）。
func sanitizedSettings(st store.Settings) map[string]any {
	return map[string]any{
		"model_aliases":          st.ModelAliases,
		"default_model":          st.DefaultModel,
		"force_model":            st.ForceModel,
		"request_timeout_sec":    st.RequestTimeout,
		"max_retries":            st.MaxRetries,
		"log_keep":               st.LogKeep,
		"cors_origin":            st.CORSOrigin,
		"auto_refresh":           st.AutoRefresh,
		"allow_credit_models":    st.AllowCreditModels,
		"model_fallback":         st.ModelFallback,
		"allow_anonymous":        st.AllowAnonymous,
		"rate_limit_enabled":     st.RateLimitEnabled,
		"rate_limit_qps":         st.RateLimitQPS,
		"rate_limit_burst":       st.RateLimitBurst,
		"rate_limit_concurrency": st.RateLimitConcurrency,
		"auto_claim":             st.AutoClaim,
		"credit_priority":        st.CreditPriority,
		"claim_after_hour":       st.ClaimAfterHour,
		"claim_after_minute":     st.ClaimAfterMinute,
		"write_back_to_ide":      st.WriteBackToIDE,
		"live_ttl_sec":           st.LiveTTLSeconds,
		"user_data_dir":          st.UserDataDir,
		"login_port":             st.LoginPort,
		"plugin_name":            st.PluginName,
		"plugin_version":         st.PluginVersion,
		"ide_name":               st.IDEName,
		"ide_version":            st.IDEVersion,
		"language":               st.Language,
		"debug_capture":          st.DebugCapture,
		"debug_capture_sample":   st.DebugCaptureSample,
		"admin_password_set":     st.AdminPassword != "",

		"websearch_enabled":        st.WebSearchEnabled,
		"websearch_provider":       st.WebSearchProvider,
		"websearch_endpoint":       st.WebSearchEndpoint,
		"websearch_api_key_set":    st.WebSearchAPIKey != "",
		"websearch_api_key_masked": codearts.Mask(st.WebSearchAPIKey),
		"websearch_max_results":    st.WebSearchMaxResults,
		"websearch_timeout_sec":    st.WebSearchTimeout,
		"websearch_fetch_pages":    st.WebSearchFetchPages,
		"websearch_max_page_chars": st.WebSearchMaxPageChars,
		"websearch_cache_ttl_sec":  st.WebSearchCacheTTL,
	}
}

// resolveKeyRef 把完整密钥或脱敏密钥解析为完整密钥。
func (s *Server) resolveKeyRef(ref string) string {
	for _, k := range s.Store.Keys() {
		if k.Key == ref || codearts.Mask(k.Key) == ref {
			return k.Key
		}
	}
	return ref
}

func extractKey(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		if v, ok := strings.CutPrefix(h, "Bearer "); ok {
			return strings.TrimSpace(v)
		}
		return strings.TrimSpace(h)
	}
	if v := r.Header.Get("x-api-key"); v != "" {
		return strings.TrimSpace(v)
	}
	return ""
}

// --- 基础端点 ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	accts := s.Store.Accounts()
	ok := 0
	for _, a := range accts {
		if a.Enabled && a.Status == "ok" {
			ok++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"accounts":   len(accts),
		"ready":      ok,
		"models":     len(s.Reg.List(nil)),
		"version":    BuildVersion,
		"commit":     BuildCommit,
		"build_time": BuildTime,
	})
}

// handleRoot 返回控制台单页；其余未知路径返回 404。
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeErr(w, http.StatusNotFound, "未找到该路径", "invalid_request_error")
		return
	}
	serveConsole(w, r)
}

// --- 工具函数 ---

func writeJSON(w http.ResponseWriter, code int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("写响应失败: %v", err)
	}
}

func writeErr(w http.ResponseWriter, code int, msg, typ string) {
	writeJSON(w, code, map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "code": code},
	})
}

// intQuery 读取整数查询参数。
func intQuery(r *http.Request, key string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(key))
	return n
}
