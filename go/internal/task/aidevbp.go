package task

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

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
	token string
	user  string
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
	payload := map[string]any{
		"huawei_cloud_id": u.DomainID,
		"domain_id":       u.DomainID,
		"username":        u.DomainName,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, aidevbpBase+"/api/v1/auth/huawei/eui-session", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// Cookie 必须覆盖 huaweicloud.com 及其子域：Session.CookieHeader() 只拼了
	// developer / harmonybp / edu 三个域，aidevbp 子域不在其中，漏了会换票 401。
	req.Header.Set("Cookie", growCookieHeaderFor(sess, aidevbpBase))
	req.Header.Set("User-Agent", sess.UserAgent())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", aidevbpBase+"/")
	resp, err := (&http.Client{Timeout: 25 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("换票请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("换票 HTTP %d: %s", resp.StatusCode, clipBody(raw))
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
	return &aidevbpSession{token: env.Data.AccessToken, user: u.DomainName}, nil
}

// aidevbpDo 带 Bearer 调本站 API。
func (s *aidevbpSession) do(method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, aidevbpBase+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", aidevbpBase+"/")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 25 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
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
		return out, fmt.Errorf("完成状态 HTTP %d: %s", st, out.Raw)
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
		return nil, fmt.Errorf("实践列表 HTTP %d: %s", st, clipBody(raw))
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

	if c, err := as.Completion(); err == nil {
		if c.DailyPractice {
			out["already"] = true
			out["msg"] = "今日已完成，无需重复"
			return out, nil
		}
	} else {
		out["completion_err"] = err.Error()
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
		return out, fmt.Errorf("上报实践失败: %w", err)
	}
	out["report_http"] = st
	if st != http.StatusOK && st != http.StatusCreated {
		return out, fmt.Errorf("上报实践 HTTP %d: %s", st, clipBody(raw))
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
		return out, fmt.Errorf("绑定状态 HTTP %d: %s", st, clipBody(raw))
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

	if c, err := as.Completion(); err == nil {
		if c.WeeklyIssue {
			out["already"] = true
			out["msg"] = "本周已完成，无需重复"
			return out, nil
		}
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
