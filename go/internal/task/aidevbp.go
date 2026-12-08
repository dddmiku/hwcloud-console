package task

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/playwright-community/playwright-go"

	"hwcloud/internal/browser"
	"hwcloud/internal/config"
	"hwcloud/internal/huawei"
)

// AI 云原生开发实践中心（aidevbp.developer.huaweicloud.com）。
//
// 2026-11-27 成长中心新增两个任务，都在这个站点：
//   - 体验AI云原生实践案例（DAILY +30）：浏览实操案例 >30 秒并点【开始实践】
//   - 给AI云原生开发实践中心提 Issue（WEEKLY +60）：在 Lingxi-HandsOn/PracticeHub 提 Issue
//
// 这个站不是纯 cookie 认证：页面用华为云 EUI SDK 拿身份，再 POST
// /api/v1/auth/huawei/eui-session 换本站自己的 access_token（Bearer）。
// 实测直接用华为云 cookie + domain_id 调 eui-session 就能换到 token，
// 不需要开浏览器 —— 纯协议可完成。

const (
	aidevbpBase = "https://aidevbp.developer.huaweicloud.com"
	// 任务要求浏览超过 30 秒；上报 dwell_ms 取 31 秒留余量。
	aidevbpDwellMs = 31000
)

// aidevbpSession 是换票后的会话。
type aidevbpSession struct {
	token  string
	user   string
	hwSess   *huawei.Session // 用于 token 失效时自动重换
	refreshed bool           // 本次调用是否已自动重换过（防死循环）
}


// growCookieHeaderFor 从 Session 的 jar 里取指定站点可用的一组 Cookie。
//
// 为什么不直接用 Session.CookieHeader()：它只拼了 developer / harmonybp /
// edu 三个域，aidevbp.developer.huaweicloud.com 不在列表里。华为云 SSO 的
// Cookie 是按 .huaweicloud.com 种下的，按父域读取即可拿到。
func growCookieHeaderFor(sess *huawei.Session, site string) string {
	cli := sess.HTTPClient()
	if cli == nil || cli.Jar == nil {
		return sess.CookieHeader()
	}
	u, err := url.Parse(site)
	if err != nil {
		return sess.CookieHeader()
	}
	u.Path = "/"
	cs := cli.Jar.Cookies(u)
	if len(cs) == 0 {
		return sess.CookieHeader()
	}
	var b strings.Builder
	for _, c := range cs {
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(c.Name)
		b.WriteByte('=')
		b.WriteString(c.Value)
	}
	return b.String()
}


// ErrAidevbpUpstreamDown 表示 aidevbp 站点后端故障（网关 502/503/504 或
// 请求超时），不是账号问题、也不是任务失败。
//
// 2026-12-07 实测：站点静态页与 JS 正常（200），但**所有** /api/v1/*
// 全部 504（nginx/1.27.5 网关超时），换多个源站 IP、带浏览器 UA 都一样。
// 这种属于上游服务不可用，应当标记为「待重试」而不是任务失败，
// 否则每天都会推 task_fail，看起来像我们的代码坏了。
var ErrAidevbpUpstreamDown = fmt.Errorf("AIDEVBP_UPSTREAM_DOWN: aidevbp 站点 API 不可用（网关超时/5xx）")

// isAidevbpUpstreamErr 判断错误是否属于「上游站点不可用」。
//
// 判据：
//   - HTTP 502 / 503 / 504（网关层错误）
//   - 请求超时 / 连接失败（站点后端不响应）
//
// 401 不在此列：那是身份问题，需要换票逻辑处理。
func isAidevbpUpstreamErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	if strings.Contains(s, "502") || strings.Contains(s, "503") ||
		strings.Contains(s, "504") {
		return true
	}
	low := strings.ToLower(s)
	return strings.Contains(low, "timeout") ||
		strings.Contains(low, "deadline exceeded") ||
		strings.Contains(low, "connection refused") ||
		strings.Contains(low, "no such host") ||
		strings.Contains(low, "eof")
}

// wrapAidevbpErr 把上游故障包装成可识别错误，其余原样返回。
func wrapAidevbpErr(err error) error {
	if err == nil {
		return nil
	}
	if isAidevbpUpstreamErr(err) {
		return fmt.Errorf("%w（原始错误：%v）", ErrAidevbpUpstreamDown, err)
	}
	return err
}

// newAidevbpSession 用当前账号的华为云 cookie 换本站 token。
func newAidevbpSession(sess *huawei.Session) (*aidevbpSession, error) {
	if sess == nil {
		return nil, fmt.Errorf("华为云会话为空")
	}
	// 从 /user/info 取 domain_id / username 作为 eui-session 的身份参数。
	// 用新站成长中心的接口（旧 devdata 已下线）。
	//
	// 必须用 NewGrowSessionForAccount(dir) 而不是 NewGrowSession()：
	// 后者读进程级全局账号（config.StateDir），批量/并发时可能拿到别的
	// 账号的 cookie，换出来的 token 就属于别人（历史事故：账号串号）。
	// sess.CookieFile 指向本账号的 state/cookies.json，目录即 state 目录。
	dir := filepath.Dir(sess.CookieFile)
	gs, err := huawei.NewGrowSessionForAccount(dir)
	if err != nil {
		return nil, fmt.Errorf("读取成长中心会话失败: %w", err)
	}
	u, err := gs.UserInfo()
	if err != nil {
		return nil, fmt.Errorf("读取用户信息失败: %w", err)
	}

	// eui-session 的身份参数。2026-12-05 站点改版后服务端加强了校验：
	//
	//   站点前端（index-Ccpv1VvI.js）取 huawei_cloud_id 的顺序是
	//   ["bbs_userID", "userId"]，即**优先 bbs_userID**。
	//   用 domain_id 冒充会直接 401 EUI login identity could not be verified
	//   （2026-12-05 实测，四个账号全中）。
	//
	//   bbs_userID 从 devdata 的 islogin 接口取（checklogin JSONP）。
	//   取不到时才退回 domain_id（旧版行为，改版前可用）。
	//
	// 注意：用 bbs_userID 换出来的是「社区身份」对应的用户行，它和早先用
	// domain_id 建的行不是同一行。每日任务（practice-starts）在这行上照常
	// 计分；但 GitCode OAuth 绑定要重新做一次（旧绑定挂在旧行上）。
	ident, ierr := euiIdentity(sess)
	if ierr != nil {
		// islogin 偶发返回空 body（2026-12-07 大号实测：HTTP 200 但
		// 响应为空，成长中心本身正常）。此时退回 domain_id ——
		// 虽然换票可能撞 23505，但比直接失败更接近原行为，
		// 且不会把「身份读取失败」误报成任务失败。
		ident = euiIdentityInfo{}
	}
	cloudID := ident.BBSUserID
	if cloudID == "" {
		cloudID = u.DomainID
	}
	domainID := ident.DomainID
	if domainID == "" {
		domainID = u.DomainID
	}
	username := ident.Username
	if username == "" {
		username = u.DomainName
	}
	payload := map[string]any{
		"huawei_cloud_id": cloudID,
		"domain_id":       domainID,
		"username":        username,
		"email":           ident.Email,
		"avatar_url":      ident.AvatarURL,
	}
	body, _ := json.Marshal(payload)

	// 换票短重试：网关 502/503/504 与瞬时超时很常见（2026-12-06 实测
	// 同一轮里有的账号 502、有的超时，几秒后重试常常就通了）。
	// 只对「上游不可用」重试，401 等身份错误直接返回。
	var raw []byte
	var lastErr error
	// 站点 2026-12-07 实测处于间歇性故障：10 次探活只有 4 次成功，
	// 失败全是 504/502。重试窗口拉到 ~90 秒（5 次），抓住成功窗口的概率
	// 明显提高（按 40% 成功率算，5 次全失败约 8%）。
	for attempt, wait := range []time.Duration{0, 8 * time.Second, 15 * time.Second, 25 * time.Second, 40 * time.Second} {
		if wait > 0 {
			time.Sleep(wait)
		}
		req, rerr := http.NewRequest(http.MethodPost, aidevbpBase+"/api/v1/auth/huawei/eui-session", bytes.NewReader(body))
		if rerr != nil {
			return nil, rerr
		}
		// Cookie 必须用 Session.CookieHeader()，不能用 growCookieHeaderFor(aidevbp)。
		//
		// 2026-12-08 实测定位：
		//   CookieHeader() 拼 developer + harmonybp + edu 三个域 → 2192 字符
		//   growCookieHeaderFor(aidevbp) 按 aidevbp 域取 jar → 只有 749 字符
		// 两者 cookie **名字**相同（25 个），但 aidevbp 域匹配到的多是
		// host-only / 空 domain 的短值，缺了带 .huaweicloud.com 域的关键
		// 会话值（SSO 相关）。结果：
		//   带 CookieHeader() → 换票 200（实测 3/3）
		//   带 growCookieHeaderFor → 换票 401（实测 6/6）
		// 这是 2026-12-05 起「EUI login identity could not be verified」
		// 反复出现的真正原因。
		ck := sess.CookieHeader()
		if strings.TrimSpace(ck) == "" {
			ck = growCookieHeaderFor(sess, aidevbpBase)
		}
		req.Header.Set("Cookie", ck)
		req.Header.Set("User-Agent", sess.UserAgent())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Referer", aidevbpBase+"/")
		resp, derr := (&http.Client{Timeout: 25 * time.Second}).Do(req)
		if derr != nil {
			lastErr = wrapAidevbpErr(fmt.Errorf("换票请求失败: %w", derr))
			if isAidevbpUpstreamErr(lastErr) {
				continue
			}
			return nil, lastErr
		}
		raw, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			lastErr = wrapAidevbpErr(fmt.Errorf("换票 HTTP %d: %s", resp.StatusCode, clipBody(raw)))
			if isAidevbpUpstreamErr(lastErr) && attempt < 4 {
				continue
			}
			return nil, lastErr
		}
		lastErr = nil
		break
	}
	if lastErr != nil {
		return nil, lastErr
	}
	var env struct {
		Code string `json:"code"`
		Data struct {
			AccessToken string `json:"access_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("换票响应解析失败: %w", err)
	}
	if env.Data.AccessToken == "" {
		return nil, fmt.Errorf("换票未返回 access_token: %s", clipBody(raw))
	}
	return &aidevbpSession{token: env.Data.AccessToken, user: username, hwSess: sess}, nil
}

// euiIdentity 是 devdata islogin（checklogin JSONP）返回的身份信息。
//
// 站点前端用 eco-login.js 的 getUserInfo 拿它，再按
// bbs_userID → userId 的顺序取 huawei_cloud_id。
type euiIdentityInfo struct {
	BBSUserID string
	DomainID  string
	Username  string
	Email     string
	AvatarURL string
}

// euiIdentity 拉取当前会话的 EUI 身份。
//
// 接口是 JSONP：checklogin({...})。解析时取第一个 "(" 和最后一个 ")"。
// Cookie 必须带上 .huaweicloud.com 父域（growCookieHeaderFor）。
func euiIdentity(sess *huawei.Session) (euiIdentityInfo, error) {
	var out euiIdentityInfo
	req, err := http.NewRequest(http.MethodGet,
		"https://devdata.huaweicloud.com/index/islogin?callback=checklogin", nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Cookie", growCookieHeaderFor(sess, "https://devdata.huaweicloud.com/"))
	req.Header.Set("User-Agent", sess.UserAgent())
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Referer", "https://devdata.huaweicloud.com/")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return out, fmt.Errorf("读取 EUI 身份失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("读取 EUI 身份 HTTP %d: %s", resp.StatusCode, clipBody(raw))
	}
	s := string(raw)
	i := strings.Index(s, "(")
	j := strings.LastIndex(s, ")")
	if i < 0 || j <= i {
		return out, fmt.Errorf("EUI 身份响应格式异常: %s", clipBody(raw))
	}
	var info struct {
		BBSUserID string `json:"bbs_userID"`
		DomainID  string `json:"domainId"`
		Username  string `json:"username"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
	}
	if err := json.Unmarshal([]byte(s[i+1:j]), &info); err != nil {
		return out, fmt.Errorf("EUI 身份解析失败: %w", err)
	}
	out.BBSUserID = info.BBSUserID
	out.DomainID = info.DomainID
	out.Username = info.Username
	out.Email = info.Email
	out.AvatarURL = info.AvatarURL
	return out, nil
}

// aidevbpDo 带 Bearer 调本站 API。
func (s *aidevbpSession) do(method, path string, body any) (int, []byte, error) {
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}

	// 对幂等 GET 与站点故障做短重试：2026-12-07 站点间歇性 502/504，
	// 单次失败不代表任务失败。POST（practice-starts）也重试 —— 服务端按
	// interaction_id 幂等，重复上报不会重复计分。
	// 只重试上游故障（5xx/超时），401/403 等直接返回。
	var lastSt int
	var lastRaw []byte
	var lastErr error
	for attempt, wait := range []time.Duration{0, 6 * time.Second, 12 * time.Second, 20 * time.Second} {
		if wait > 0 {
			time.Sleep(wait)
		}
		var rd io.Reader
		if payload != nil {
			rd = bytes.NewReader(payload)
		}
		req, err := http.NewRequest(method, aidevbpBase+path, rd)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+s.token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Referer", aidevbpBase+"/")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, derr := (&http.Client{Timeout: 25 * time.Second}).Do(req)
		if derr != nil {
			lastErr = wrapAidevbpErr(derr)
			lastSt, lastRaw = 0, nil
			if isAidevbpUpstreamErr(lastErr) && attempt < 3 {
				continue
			}
			return 0, nil, lastErr
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		lastSt, lastRaw, lastErr = resp.StatusCode, raw, nil
		if (resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504) && attempt < 3 {
			continue
		}
		// 401 且本会话还没重换过：token 可能刚签发就失效（2026-12-08
		// 实测站点偶发：换票 200，紧接着 Completion 401）。重换一次再试，
		// 只做一次避免死循环。
		if resp.StatusCode == http.StatusUnauthorized && !s.refreshed && s.hwSess != nil {
			s.refreshed = true
			if ns, rerr := newAidevbpSession(s.hwSess); rerr == nil && ns.token != "" {
				s.token = ns.token
				// 用新 token 重试本请求（range 会继续到下一个 attempt）
				continue
			}
		}
		return lastSt, lastRaw, nil
	}
	return lastSt, lastRaw, lastErr
}

// aidevbpCompletion 查两个任务的完成状态。
type aidevbpCompletion struct {
	DailyPractice bool
	WeeklyIssue   bool
	Raw           string
}

func (s *aidevbpSession) Completion() (aidevbpCompletion, error) {
	var out aidevbpCompletion
	st, raw, err := s.do(http.MethodGet, "/api/v1/growth/points/completion", nil)
	if err != nil {
		return out, err
	}
	out.Raw = clipBody(raw)
	if st != http.StatusOK {
		return out, wrapAidevbpErr(fmt.Errorf("完成状态 HTTP %d: %s", st, out.Raw))
	}
	var env struct {
		Data struct {
			DailyPractice struct {
				Completed bool `json:"completed"`
			} `json:"daily_practice"`
			WeeklyIssue struct {
				Completed bool `json:"completed"`
			} `json:"weekly_issue"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return out, fmt.Errorf("完成状态解析失败: %w", err)
	}
	out.DailyPractice = env.Data.DailyPractice.Completed
	out.WeeklyIssue = env.Data.WeeklyIssue.Completed
	return out, nil
}

// aidevbpPractice 是实践案例的摘要（只保留用到的字段）。
type aidevbpPractice struct {
	ID                 string `json:"id"`
	Title              string `json:"title"`
	Status             string `json:"status"`
	StartButtonEnabled bool   `json:"start_button_enabled"`
}

// listPractices 列可实操的实践案例。
func (s *aidevbpSession) listPractices(pageSize int) ([]aidevbpPractice, error) {
	if pageSize <= 0 {
		pageSize = 30
	}
	st, raw, err := s.do(http.MethodGet,
		fmt.Sprintf("/api/v1/practices?page=1&page_size=%d", pageSize), nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, wrapAidevbpErr(fmt.Errorf("实践列表 HTTP %d: %s", st, clipBody(raw)))
	}
	var env struct {
		Data struct {
			Items []aidevbpPractice `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("实践列表解析失败: %w", err)
	}
	return env.Data.Items, nil
}

// RunAINativeDailyCase 完成「体验AI云原生实践案例」（DAILY +30）。
//
// 链路（全部纯协议，2026-11-27 实测）：
//  1. 换本站 token（华为云 cookie → eui-session）
//  2. 查完成状态，已完成直接返回
//  3. 挑一个 start_button_enabled 的实践案例
//  4. 打开详情（GET /api/v1/practices/{id}）—— 对应「浏览案例内容」
//  5. 上报 practice-starts（dwell_ms=31s）—— 对应「浏览>30秒 + 点开始实践」
//  6. 再查完成状态确认
//
// 注意 dwell_ms 是客户端上报值，但服务端是否二次校验（真实停留时长/
// interaction_id 去重）未知。这里如实上报 31 秒并明确标注是模拟时长，
// 若平台要求真实浏览器行为再改浏览器方案。
func RunAINativeDailyCase(sess *huawei.Session) (map[string]any, error) {
	out := map[string]any{"task": "ai_native_daily_case"}
	as, err := newAidevbpSession(sess)
	if err != nil {
		return out, err
	}
	out["user"] = as.user

	// 完成状态查询同时也是 token 有效性校验。
	//
	// 2026-12-08 踩坑：早先这里把 Completion() 的错误只记进
	// completion_err 就继续往下跑，结果拿着无效/空 token 去调
	// practice-starts，报「上报实践 HTTP 401: Authentication required」——
	// 表面看是上报失败，实际根因在换票。这里改成：查询失败就直接返回，
	// 把换票/鉴权错误如实暴露出来，不再产生误导性的下游 401。
	c, cerr := as.Completion()
	if cerr != nil {
		return out, cerr
	}
	if c.DailyPractice {
		out["already"] = true
		out["msg"] = "今日已完成，无需重复"
		return out, nil
	}

	practices, err := as.listPractices(30)
	if err != nil {
		return out, err
	}
	var pick *aidevbpPractice
	for i := range practices {
		p := &practices[i]
		if p.Status == "published" && p.StartButtonEnabled {
			pick = p
			break
		}
	}
	if pick == nil {
		return out, fmt.Errorf("没有可实操的实践案例（start_button_enabled=true）")
	}
	out["practice_id"] = pick.ID
	out["practice_title"] = pick.Title

	// 浏览详情（对应「浏览案例内容」这一步）
	if st, raw, derr := as.do(http.MethodGet, "/api/v1/practices/"+pick.ID, nil); derr != nil {
		out["detail_err"] = derr.Error()
	} else if st != http.StatusOK {
		out["detail_err"] = fmt.Sprintf("HTTP %d: %s", st, clipBody(raw))
	}

	// 上报开始实践（dwell_ms 取 31 秒）
	interactionID := fmt.Sprintf("%d_%s", time.Now().UnixMilli(), pick.ID)
	payload := map[string]any{
		"interaction_id": interactionID,
		"practice_id":    pick.ID,
		"dwell_ms":       aidevbpDwellMs,
	}
	st, raw, err := as.do(http.MethodPost, "/api/v1/analytics/practice-starts", payload)
	if err != nil {
		return out, wrapAidevbpErr(fmt.Errorf("上报实践失败: %w", err))
	}
	out["report_http"] = st
	if st != http.StatusOK && st != http.StatusCreated {
		return out, wrapAidevbpErr(fmt.Errorf("上报实践 HTTP %d: %s", st, clipBody(raw)))
	}

	// 服务端结算有延迟，退避复查
	var last aidevbpCompletion
	for i, wait := range []time.Duration{0, 10 * time.Second, 20 * time.Second, 30 * time.Second} {
		if wait > 0 {
			time.Sleep(wait)
		}
		c, cerr := as.Completion()
		if cerr != nil {
			continue
		}
		last = c
		if c.DailyPractice {
			out["completed"] = true
			out["check_attempts"] = i + 1
			out["msg"] = "已完成：浏览实践案例并开始实践"
			return out, nil
		}
	}
	out["completed"] = false
	out["pending_check"] = true
	out["completion_raw"] = last.Raw
	out["msg"] = "已上报实践开始，但完成状态尚未结算（服务端延迟），稍后重跑会自动跳过"
	return out, nil
}

// aidevbpBinding 是 GitCode OAuth 绑定状态。
type aidevbpBinding struct {
	Bound       bool   `json:"bound"`
	Username    string `json:"-"`
	RawUsername string `json:"-"`
}

// Binding 查当前账号是否已绑定 GitCode。
//
// 周常提 Issue 的判定在 aidevbp 侧：只有通过本站 OAuth 绑定的 GitCode
// 账号提交的 Issue 才会被计入。没绑定就直接在 GitCode 上提 Issue 是白提。
func (s *aidevbpSession) Binding() (aidevbpBinding, error) {
	var out aidevbpBinding
	st, raw, err := s.do(http.MethodGet, "/api/v1/growth/gitcode/binding", nil)
	if err != nil {
		return out, err
	}
	if st != http.StatusOK {
		return out, wrapAidevbpErr(fmt.Errorf("绑定状态 HTTP %d: %s", st, clipBody(raw)))
	}
	var env struct {
		Data struct {
			Bound   bool `json:"bound"`
			Binding struct {
				GitcodeUsername string `json:"gitcode_username"`
			} `json:"binding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return out, fmt.Errorf("绑定状态解析失败: %w", err)
	}
	out.Bound = env.Data.Bound
	out.Username = env.Data.Binding.GitcodeUsername
	return out, nil
}

// RunAINativeWeeklyIssue 完成「给AI云原生开发实践中心提 Issue」（WEEKLY +60）。
//
// 在 Lingxi-HandsOn/PracticeHub 提 Issue。复用现有 GitCode 提 Issue 能力
// （task.CreateIssue），但仓库不同。完成状态仍以本站 completion 为准。
func RunAINativeWeeklyIssue(sess *huawei.Session, title, body string) (map[string]any, error) {
	out := map[string]any{"task": "ai_native_weekly_issue"}
	as, err := newAidevbpSession(sess)
	if err != nil {
		return out, err
	}
	out["user"] = as.user

	// 同每日任务：完成状态查询失败直接返回，避免拿坏 token 继续调接口。
	c, cerr := as.Completion()
	if cerr != nil {
		return out, cerr
	}
	if c.WeeklyIssue {
		out["already"] = true
		out["msg"] = "本周已完成，无需重复"
		return out, nil
	}

	// 先查 GitCode OAuth 绑定。
	//
	// 这一步不能省：aidevbp 只认通过本站 OAuth 绑定的 GitCode 账号提交的
	// Issue。没绑定时直接去 GitCode 提 Issue，Issue 能提交成功，但
	// weekly_issue.completed 永远是 false —— 白往仓库里发内容。
	// 绑定是 OAuth 跳转 + GitCode 侧确认，无法纯协议完成，如实报 need_manual。
	bind, berr := as.Binding()
	if berr != nil {
		out["binding_err"] = berr.Error()
	}
	if !bind.Bound {
		out["need_manual"] = true
		out["binding"] = map[string]any{"bound": false}
		out["msg"] = "需先在 aidevbp 实践中心完成 GitCode OAuth 绑定（人工一次），绑定后才能提交计入积分的 Issue"
		return out, nil
	}
	out["gitcode_user"] = bind.Username

	// 在指定仓提 Issue（复用现有 GitCode 能力，仓库地址见任务定义）
	res, err := CreateIssueInRepo("Lingxi-HandsOn/PracticeHub", title, body, "feature", true, false)
	if err != nil {
		return out, err
	}
	out["issue"] = res

	var last aidevbpCompletion
	for i, wait := range []time.Duration{0, 15 * time.Second, 30 * time.Second, 45 * time.Second} {
		if wait > 0 {
			time.Sleep(wait)
		}
		c, cerr := as.Completion()
		if cerr != nil {
			continue
		}
		last = c
		if c.WeeklyIssue {
			out["completed"] = true
			out["check_attempts"] = i + 1
			out["msg"] = "已完成：Issue 已提交并计入积分"
			return out, nil
		}
	}
	out["completed"] = false
	out["pending_check"] = true
	out["completion_raw"] = last.Raw
	out["msg"] = "Issue 已提交，完成状态待结算（每周一次，稍后重跑会跳过）"
	return out, nil
}

// AINativeStatus 只读查询两个任务的完成状态（供面板/诊断）。
func AINativeStatus(sess *huawei.Session) (map[string]any, error) {
	as, err := newAidevbpSession(sess)
	if err != nil {
		return nil, err
	}
	c, err := as.Completion()
	if err != nil {
		return map[string]any{"user": as.user, "error": err.Error(), "raw": c.Raw}, nil
	}
	return map[string]any{
		"user":           as.user,
		"daily_practice": c.DailyPractice,
		"weekly_issue":   c.WeeklyIssue,
	}, nil
}

// BindGitCodeOAuth 用本账号已保存的 GitCode 会话完成 aidevbp 侧 OAuth 绑定。
//
// 链路（2026-12-02 实测）：
//  1. POST /api/v1/growth/gitcode/authorize 取 GitCode 授权页 URL
//  2. 用账号自己的 gitcode_state.json 打开授权页（账号已登录 GitCode，
//     页面直接显示「授权 AI云原生开发实践平台 / <用户名>」）
//  3. 点「授权」，GitCode 302 回 https://aidevbp.../oauth/gitcode/callback?code=..
//  4. 回调页前端自己会 POST /api/v1/growth/gitcode/callback 完成绑定
//  5. 复查 /api/v1/growth/gitcode/binding 确认 bound=true
//
// 为什么不手工 POST callback：state 是 aidevbp 签的 JWT，code 一次性，
// 让页面自己走完整流程最稳（且这正是网页端真实行为）。
//
// 前置：stateDir 下必须有 gitcode_state.json（各账号登录 GitCode 后都有）。
func BindGitCodeOAuth(sess *huawei.Session, stateDir string, headless bool) (map[string]any, error) {
	out := map[string]any{"task": "aidevbp_gitcode_bind"}
	as, err := newAidevbpSession(sess)
	if err != nil {
		return out, err
	}
	out["user"] = as.user

	// 已绑定就不重复
	if b, err := as.Binding(); err == nil && b.Bound {
		out["ok"] = true
		out["already"] = true
		out["gitcode_user"] = b.Username
		out["msg"] = "GitCode 已绑定，无需重复"
		return out, nil
	}

	// 1. 取授权地址
	st, raw, err := as.do(http.MethodPost, "/api/v1/growth/gitcode/authorize", map[string]any{})
	if err != nil {
		return out, fmt.Errorf("取授权地址失败: %w", err)
	}
	if st != http.StatusOK {
		return out, fmt.Errorf("取授权地址 HTTP %d: %s", st, clipBody(raw))
	}
	var authEnv struct {
		Data struct {
			AuthorizeURL string `json:"authorize_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &authEnv); err != nil {
		return out, fmt.Errorf("授权地址解析失败: %w", err)
	}
	au := authEnv.Data.AuthorizeURL
	if au == "" {
		return out, fmt.Errorf("服务端未返回 authorize_url: %s", clipBody(raw))
	}

	// 2. 用本账号的 GitCode 会话打开授权页
	gcState := filepath.Join(stateDir, "gitcode_state.json")
	if _, serr := os.Stat(gcState); serr != nil {
		return out, fmt.Errorf("未找到 GitCode 会话 %s，请先登录 GitCode", gcState)
	}
	if err := browser.EnsureDriver(); err != nil {
		return out, err
	}
	pw, err := playwright.Run()
	if err != nil {
		return out, err
	}
	defer pw.Stop()

	// GitCode 对无头浏览器有行为判定，必须 headed（DISPLAY=:99）。
	br, ctx, err := browser.NewStorageContextUA(pw, gcState, headless, config.DefaultUA)
	if err != nil {
		return out, err
	}
	defer br.Close()
	defer ctx.Close()

	page, err := ctx.NewPage()
	if err != nil {
		return out, err
	}

	// 关键一步：回调页（aidevbp origin）会自己 POST
	// /api/v1/growth/gitcode/callback，但它只在 localStorage 里有
	// practicehub.access_token 时才带 Authorization。浏览器上下文是
	// GitCode 的 storage state，aidevbp 的 localStorage 是空的，
	// 不注入就会在回调页看到「Authentication required」。
	//
	// 所以先打开 aidevbp 首页（静态页，不需要华为云 cookie），
	// 把刚换到的 token 写进 localStorage，再跳去 GitCode 授权。
	if _, err := page.Goto(aidevbpBase+"/", playwright.PageGotoOptions{
		WaitUntil: playwright.WaitUntilStateDomcontentloaded,
		Timeout:   playwright.Float(45000),
	}); err != nil {
		return out, fmt.Errorf("打开 aidevbp 首页失败: %v", err)
	}
	if _, err := page.Evaluate(`(tok) => {
		localStorage.setItem('practicehub.access_token', tok);
		return true;
	}`, as.token); err != nil {
		return out, fmt.Errorf("注入 aidevbp token 失败: %v", err)
	}
	out["token_injected"] = true

	// 3. 点授权。按钮文案实测「授权」；英文界面是 Authorize。
	if _, err := page.Goto(au, playwright.PageGotoOptions{
		WaitUntil: playwright.WaitUntilStateDomcontentloaded,
		Timeout:   playwright.Float(60000),
	}); err != nil {
		return out, fmt.Errorf("打开授权页失败: %v", err)
	}
	page.WaitForTimeout(4000)

	// 记录授权页展示的 GitCode 账号，便于核对是不是绑对了号
	if v, err := page.Evaluate(`() => (document.body.innerText || '').slice(0, 400)`); err == nil {
		out["authorize_page"] = fmt.Sprint(v)
	}

	clicked := false
	for _, label := range []string{"授权", "同意授权", "确认授权", "Authorize", "Allow"} {
		loc := page.Locator(fmt.Sprintf(`button:has-text("%s")`, label))
		if n, _ := loc.Count(); n == 0 {
			continue
		}
		if vis, _ := loc.First().IsVisible(); !vis {
			continue
		}
		if err := loc.First().Click(playwright.LocatorClickOptions{Timeout: playwright.Float(8000)}); err == nil {
			clicked = true
			out["clicked_label"] = label
			break
		}
	}
	if !clicked {
		body, _ := page.Locator("body").InnerText()
		out["ok"] = false
		out["url"] = page.URL()
		out["page"] = clipBody([]byte(body))
		out["msg"] = "没找到授权按钮：GitCode 会话可能已失效，或页面改版"
		return out, nil
	}

	// 4. 等回调页完成绑定（页面自己 POST callback）
	var bound bool
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		page.WaitForTimeout(1500)
		u := page.URL()
		if !strings.Contains(u, "/oauth/gitcode/callback") && !strings.Contains(u, "aidevbp.developer.huaweicloud.com") {
			continue
		}
		if b, berr := as.Binding(); berr == nil && b.Bound {
			bound = true
			out["gitcode_user"] = b.Username
			break
		}
	}

	// 回调页可能还没跑完，再给一次机会
	if !bound {
		if b, berr := as.Binding(); berr == nil && b.Bound {
			bound = true
			out["gitcode_user"] = b.Username
		}
	}
	out["url"] = page.URL()
	if bound {
		out["ok"] = true
		out["msg"] = "GitCode OAuth 绑定成功"
		return out, nil
	}
	body, _ := page.Locator("body").InnerText()
	out["ok"] = false
	out["page"] = clipBody([]byte(body))
	out["msg"] = "授权已点击但绑定未生效：回调页可能报错，请查看 page 字段"
	return out, nil
}

// DefaultAINativeIssue 返回 PracticeHub Issue 的默认标题与正文。
//
// CLI 没有 data/ 目录时用它；面板优先读 data/issue_practicehub.md。
func DefaultAINativeIssue() (string, string) {
	return "建议为实践列表增加按难度与场景的组合筛选",
		"## 背景\n\n实践广场目前只能单选筛选，想找「中级难度 + 码道基础 + GitCode」这类组合需要多次切换。\n\n## 期望功能\n\n支持多条件组合筛选，并在从详情页返回列表时保留筛选状态。\n\n## 补充说明\n\n可以先把筛选条件写进 URL query，刷新和分享链接都能复现同一份列表。"
}
