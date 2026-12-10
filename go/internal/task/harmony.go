package task

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"hwcloud/internal/huawei"
)

// 鸿蒙开发实践中心的成长任务（harmonybp.developer.huaweicloud.com）。
//
// 这一组任务是纯协议可解的 —— 前端是个 Vue SPA，但它调的接口都在
// 同一个域下的 /api/growth/*，鉴权就是华为云会话 Cookie（和 edu 那套
// 是同一个 domainid 体系），所以不需要开浏览器。
//
// 接口清单（从 assets/LayoutComponent.vue_*.js 里还原，前端用的就是这些）：
//
//	GET  /api/growth/tasks                      任务列表（含 evaluator / need_seconds）
//	GET  /api/growth/tasks/<key>                任务详情
//	GET  /api/growth/bindings                   GitCode 绑定状态
//	POST /api/growth/tasks/<key>/sessions       开计时会话 → {session_id}
//	POST /api/growth/sessions/<sid>/heartbeat   心跳，返回新 session_id
//	POST /api/growth/tasks/<key>/submit         外部核验类任务提交
//
// 最容易踩的坑：**每次心跳服务端都会签发一个新的 session_id**，
// 前端拿到后会覆盖旧的（见 CaseDetailView 的 M() 函数）。
// 如果一直用最初那个 token 发心跳，服务端判为无效会话，
// accumulated_ms 会被清零 —— 表现是计时跑到 15 秒后突然归零，
// 永远到不了 30 秒。必须每一轮都用上一轮返回的 session_id。

const (
	harmonyBase    = "https://harmonybp.developer.huaweicloud.com"
	harmonyTaskKey = "case-view-daily"
	// 心跳间隔。前端是 5 秒（mr=5e3），服务端 max_gap_ms 是 15000，
	// 留足余量取 5 秒。
	harmonyBeatInterval = 5 * time.Second

	// errGitCodeExpired 是 GitCode 会话过期的错误前缀。
	//
	// GITCODE_ACCESS_TOKEN 是 exp - iat = 24h 的 JWT，每天定时跑必然过期。
	// 用固定前缀让调用方能用 strings.Contains 判定，而不是去匹配
	// 「HTTP 401」「NOT_LOGIN_ERROR」「420」这些会随上游文案变化的字符串。
	// 触发重登的代码在 web 层的 runDaily（那里持有账号锁，
	// 调 LoginGitCodeAuto 才会写到正确的账号目录）。
	errGitCodeExpired = "GITCODE_EXPIRED: "
)

// HarmonyTask HarmonyOS 实践中心任务执行结果
type HarmonyTask struct {
	TaskKey   string `json:"task_key"`
	Name      string `json:"name"`
	Points    int    `json:"points"`
	Done      bool   `json:"done"`
	ElapsedMs int    `json:"elapsed_ms"`
	Status    string `json:"status"`
	Err       string `json:"error,omitempty"`
}

// harmonyClient 用账号的 Cookie 访问鸿蒙实践中心。
type harmonyClient struct {
	cookie string
	ua     string
	http   *http.Client
}

func newHarmonyClient(sess *huawei.Session) (*harmonyClient, error) {
	if sess == nil {
		return nil, fmt.Errorf("会话为空")
	}
	ck := sess.CookieHeader()
	if strings.TrimSpace(ck) == "" {
		return nil, fmt.Errorf("账号 Cookie 为空，请先登录")
	}
	ua := sess.UA
	if ua == "" {
		ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
			"(KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
	}
	return &harmonyClient{
		cookie: ck,
		ua:     ua,
		http:   &http.Client{Timeout: 25 * time.Second},
	}, nil
}

func (c *harmonyClient) call(path, method string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, harmonyBase+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", c.ua)
	req.Header.Set("Cookie", c.cookie)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", harmonyBase+"/")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

// harmonyClip 截断响应体，避免把整页 HTML 塞进错误信息。
func harmonyClip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

type harmonyTaskBrief struct {
	TaskKey     string `json:"task_key"`
	Name        string `json:"name"`
	Evaluator   string `json:"evaluator"`
	Period      string `json:"period"`
	PointsHint  int    `json:"points_hint"`
	TodayStatus string `json:"today_status"`
	NeedSeconds int    `json:"need_seconds"`
}

// HarmonyTasks 列出鸿蒙实践中心的成长任务。
func HarmonyTasks(sess *huawei.Session) ([]HarmonyTask, error) {
	c, err := newHarmonyClient(sess)
	if err != nil {
		return nil, err
	}
	status, raw, err := c.call("/api/growth/tasks", http.MethodGet, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("任务列表 HTTP %d: %s", status, harmonyClip(string(raw)))
	}
	var resp struct {
		Tasks []harmonyTaskBrief `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("解析任务列表失败: %v", err)
	}
	out := make([]HarmonyTask, 0, len(resp.Tasks))
	for _, t := range resp.Tasks {
		out = append(out, HarmonyTask{
			TaskKey: t.TaskKey,
			Name:    t.Name,
			Points:  t.PointsHint,
			Status:  t.TodayStatus,
			Done:    t.TodayStatus == "done",
		})
	}
	return out, nil
}

// harmonyCaseID 取任意一个已发布的案例 ID。
//
// dwell 类任务要求 case_id 是真实案例 —— 传 null 服务端不报错，
// 但会把它当成「没有具体案例」的会话，计时结果不计数。
func (c *harmonyClient) harmonyCaseID() (string, error) {
	status, raw, err := c.call("/api/cases?page_size=1", http.MethodGet, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("案例列表 HTTP %d", status)
	}
	var resp struct {
		Cases []struct {
			ID string `json:"id"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", err
	}
	if len(resp.Cases) == 0 || resp.Cases[0].ID == "" {
		return "", fmt.Errorf("案例列表为空")
	}
	return resp.Cases[0].ID, nil
}

// RunHarmonyDwell 完成「每日浏览一个案例」。
//
// 流程：开 session → 每 5 秒心跳 → 累积到 need_seconds 服务端自己结算。
// 关键：每轮心跳返回的新 session_id 必须接上（见文件头说明）。
func RunHarmonyDwell(sess *huawei.Session, maxSeconds int) (map[string]any, error) {
	c, err := newHarmonyClient(sess)
	if err != nil {
		return nil, err
	}
	if maxSeconds <= 0 {
		maxSeconds = 120
	}

	// 已完成就直接返回，不用再跑一遍
	status, raw, err := c.call("/api/growth/tasks/"+harmonyTaskKey, http.MethodGet, nil)
	if err == nil && status == http.StatusOK {
		var t harmonyTaskBrief
		if json.Unmarshal(raw, &t) == nil {
			switch t.TodayStatus {
			case "done", "awarding", "award_failed", "failed_terminal":
				return map[string]any{
					"task_key": harmonyTaskKey,
					"already":  true,
					"status":   t.TodayStatus,
					"msg":      "今日已完成，无需重复",
				}, nil
			}
		}
	}

	caseID, err := c.harmonyCaseID()
	if err != nil {
		return nil, fmt.Errorf("取案例 ID 失败: %v", err)
	}

	status, raw, err = c.call("/api/growth/tasks/"+harmonyTaskKey+"/sessions",
		http.MethodPost, map[string]any{"case_id": caseID})
	if err != nil {
		return nil, err
	}
	if status == http.StatusConflict {
		return map[string]any{"task_key": harmonyTaskKey, "already": true, "msg": "本周期已完成"}, nil
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("开计时会话 HTTP %d: %s", status, harmonyClip(string(raw)))
	}
	var started struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(raw, &started); err != nil || started.SessionID == "" {
		return nil, fmt.Errorf("开计时会话返回异常: %s", harmonyClip(string(raw)))
	}

	sid := started.SessionID
	deadline := time.Now().Add(time.Duration(maxSeconds) * time.Second)
	var lastAcc int
	beats := 0

	for time.Now().Before(deadline) {
		status, raw, err = c.call("/api/growth/sessions/"+sid+"/heartbeat",
			http.MethodPost, map[string]any{"session_id": sid})
		if err != nil {
			return nil, err
		}
		if status == http.StatusUnauthorized {
			return nil, fmt.Errorf("登录态失效（401），请重新登录华为云")
		}
		if status == http.StatusNotFound || status == http.StatusConflict {
			return map[string]any{
				"task_key": harmonyTaskKey,
				"already":  true,
				"msg":      fmt.Sprintf("会话已结束（HTTP %d），可能已完成", status),
			}, nil
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("心跳 HTTP %d: %s", status, harmonyClip(string(raw)))
		}

		var beat struct {
			SessionID     string `json:"session_id"`
			AccumulatedMs int    `json:"accumulated_ms"`
			Completed     bool   `json:"completed"`
			AwardStatus   string `json:"award_status"`
			Points        int    `json:"points"`
		}
		if err := json.Unmarshal(raw, &beat); err != nil {
			return nil, fmt.Errorf("解析心跳失败: %v", err)
		}
		beats++
		lastAcc = beat.AccumulatedMs

		// 关键：跟着服务端签发的新 token 走，否则累积时间会被清零
		if beat.SessionID != "" {
			sid = beat.SessionID
		}

		if beat.Completed {
			return map[string]any{
				"task_key":     harmonyTaskKey,
				"done":         true,
				"elapsed_ms":   beat.AccumulatedMs,
				"award_status": beat.AwardStatus,
				"points":       beat.Points,
				"beats":        beats,
			}, nil
		}
		time.Sleep(harmonyBeatInterval)
	}

	return map[string]any{
		"task_key":   harmonyTaskKey,
		"done":       false,
		"elapsed_ms": lastAcc,
		"beats":      beats,
		"msg":        fmt.Sprintf("超过 %d 秒仍未完成（累积 %d ms）", maxSeconds, lastAcc),
	}, nil
}

// HarmonyStarStatus 查 GitCode Star 任务的状态（纯协议，只读）。
func HarmonyStarStatus(sess *huawei.Session) (map[string]any, error) {
	c, err := newHarmonyClient(sess)
	if err != nil {
		return nil, err
	}
	status, raw, err := c.call("/api/growth/tasks/gitcode-star", http.MethodGet, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", status, harmonyClip(string(raw)))
	}
	var resp struct {
		Task struct {
			TaskKey     string   `json:"task_key"`
			Name        string   `json:"name"`
			TodayStatus string   `json:"today_status"`
			GitBound    bool     `json:"git_bound"`
			GitLogin    string   `json:"git_login"`
			GitName     string   `json:"git_name"`
			Orgs        []string `json:"orgs"`
			Match       string   `json:"match"`
		} `json:"task"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	t := resp.Task
	return map[string]any{
		"task_key":     t.TaskKey,
		"name":         t.Name,
		"status":       t.TodayStatus,
		"git_bound":    t.GitBound,
		"git_login":    t.GitLogin,
		"git_name":     t.GitName,
		"orgs":         t.Orgs,
		"match":        t.Match,
		"need_binding": !t.GitBound,
	}, nil
}

// ---------- GitCode Star 任务（每日 +30）----------

// GitCode 的 star 接口是纯协议的：
//
//	POST https://web-api.gitcode.com/api/v2/projects/<id>/star
//
// 实测 200 + {"star_count": N}，星数立刻 +1，不需要点页面上的按钮。
// 这个接口只认 Cookie（GITCODE_ACCESS_TOKEN 那个 JWT 已过期时也能用，
// 会话 cookie 还有效就行）。
//
// 2026-12-10 实测：/api/v2 项目接口已从 gitcode.com 迁到 web-api 子域。
// gitcode.com/api/v2/projects/<id>/star 现在返回 404，
// web-api.gitcode.com 上同样的路径返回 200。组织仓库列表仍在 gitcode.com。
//
// 找仓库用：GET /api/v5/orgs/<org>/repos?page=1&per_page=100
// 查「本账号是否已 star」用：GET web-api/api/v2/projects/<id>（返回 starred 字段）

const (
	gitcodeAPI    = "https://gitcode.com"
	gitcodeWebAPI = "https://web-api.gitcode.com"
	gitcodeUA     = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/156.0.0.0 Safari/537.36"
	harmonyOrg = "harmony-practice-center"
)

// gitcodeHostFor 按路径选择 GitCode 的 API 主机。
//
// /api/v2 项目相关接口（详情、star/unstar）在 web-api 子域；
// /api/v5 组织接口在 gitcode.com 主站。混用会拿到 404/401。
func gitcodeHostFor(path string) string {
	if strings.HasPrefix(path, "/api/v2/") {
		return gitcodeWebAPI
	}
	return gitcodeAPI
}

// gitcodeRepo 组织仓库的简要信息
type gitcodeRepo struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	HTMLURL string `json:"html_url"`
	Stars   int    `json:"stargazers_count"`
}

// gitcodeCookie 从 gitcode_state.json 里拼 Cookie 头。
func gitcodeCookie(stateDir string) (string, error) {
	raw, err := os.ReadFile(gitcodeStateFileIn(stateDir))
	if err != nil {
		return "", fmt.Errorf("未找到 GitCode 会话：%v", err)
	}
	var st struct {
		Cookies []struct {
			Name   string `json:"name"`
			Value  string `json:"value"`
			Domain string `json:"domain"`
		} `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return "", fmt.Errorf("解析 GitCode 会话失败：%v", err)
	}
	var b strings.Builder
	for _, c := range st.Cookies {
		if !strings.Contains(c.Domain, "gitcode") {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(c.Name)
		b.WriteByte('=')
		b.WriteString(c.Value)
	}
	if b.Len() == 0 {
		return "", fmt.Errorf("GitCode 会话里没有可用 Cookie")
	}
	return b.String(), nil
}

func gitcodeCall(cookie, path, method string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	host := gitcodeHostFor(path)
	req, err := http.NewRequest(method, host+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", gitcodeUA)
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", gitcodeAPI+"/")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	cli := &http.Client{Timeout: 25 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

// gitcodeProjectStarred 查某个仓库当前账号是否已经 star 过。
//
// 为什么要查：仓库列表的 stargazers_count 是全局星数，和本账号无关。
// 旧实现按「星数最少」猜未 star 的仓库，经常挑中已 star 的，
// POST /star 对已 star 的仓库是幂等的（返回 200 但不新增），
// 于是核验一直不过、任务天天失败。
//
// web-api 的项目详情里 starred 才是本账号维度的准确值。
func gitcodeProjectStarred(cookie string, id int) (bool, error) {
	st, raw, err := gitcodeCall(cookie,
		fmt.Sprintf("/api/v2/projects/%d", id), http.MethodGet, nil)
	if err != nil {
		return false, err
	}
	if st != http.StatusOK {
		return false, fmt.Errorf("项目详情 HTTP %d: %s", st, harmonyClip(string(raw)))
	}
	var p struct {
		Starred bool `json:"starred"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return false, fmt.Errorf("解析项目详情失败: %v", err)
	}
	return p.Starred, nil
}

// listGitcodeRepos 列组织的仓库。
//
// GitCode 对公共机器人账号（p_repoRobot）有全平台共享的小时限流
// （10 万次/小时，2026-11-25 实测撞上）：高峰期 429 是**瞬时**的，
// 隔 20 秒重试就能过。这里带 3 次退避重试，避免整步直接失败。
func listGitcodeRepos(cookie, org string) ([]gitcodeRepo, error) {
	var lastErr error
	backoff := []time.Duration{0, 20 * time.Second, 45 * time.Second}
	for _, wait := range backoff {
		if wait > 0 {
			time.Sleep(wait)
		}
		st, raw, err := gitcodeCall(cookie,
			"/api/v5/orgs/"+org+"/repos?page=1&per_page=100", http.MethodGet, nil)
		if err != nil {
			lastErr = err
			continue
		}
		if st == http.StatusTooManyRequests {
			lastErr = fmt.Errorf("仓库列表 HTTP %d: %s", st, harmonyClip(string(raw)))
			continue
		}
		if st != http.StatusOK {
			return nil, fmt.Errorf("仓库列表 HTTP %d: %s", st, harmonyClip(string(raw)))
		}
		var repos []gitcodeRepo
		if err := json.Unmarshal(raw, &repos); err != nil {
			return nil, fmt.Errorf("解析仓库列表失败: %v", err)
		}
		return repos, nil
	}
	return nil, lastErr
}

// RunHarmonyStar 完成「Star 鸿蒙开发实践中心案例仓」(+30)。
//
// 三步，全部纯协议：
//  1. 从组织的仓库列表里挑一个还没 star 的（star 数最少的优先 ——
//     已 star 的仓库不会再让接口返回错误，只能靠计数变化判断，
//     所以直接挑星数最少的，通常就是没 star 过的）
//  2. POST /api/v2/projects/<id>/star
//  3. POST /api/growth/tasks/gitcode-star/submit {"payload":{"action":"check"}}
//     让华为云去核验 —— 只 star 不 check，任务状态一直是 todo。
//
// 第 3 步是最容易漏的：external_check 类任务不会自动轮询，
// 必须显式触发一次 check。action 传别的值都报 400 unknown_action。
func RunHarmonyStar(sess *huawei.Session, stateDir string) (map[string]any, error) {
	c, err := newHarmonyClient(sess)
	if err != nil {
		return nil, err
	}

	// 先看绑定状态，没绑定就别白忙
	if st, raw, err := c.call("/api/growth/tasks/gitcode-star", http.MethodGet, nil); err == nil && st == http.StatusOK {
		var resp struct {
			Task struct {
				TodayStatus string `json:"today_status"`
				GitBound    bool   `json:"git_bound"`
			} `json:"task"`
		}
		if json.Unmarshal(raw, &resp) == nil {
			switch resp.Task.TodayStatus {
			case "done", "awarding", "award_failed", "failed_terminal":
				return map[string]any{
					"task_key": "gitcode-star",
					"already":  true,
					"status":   resp.Task.TodayStatus,
					"msg":      "今日已完成，无需重复",
				}, nil
			}
			if !resp.Task.GitBound {
				return map[string]any{
					"task_key":     "gitcode-star",
					"need_binding": true,
					"msg":          "GitCode 未绑定到鸿蒙实践中心，请先运行 harmony-bind",
				}, nil
			}
		}
	}

	cookie, err := gitcodeCookie(stateDir)
	if err != nil {
		return nil, err
	}

	repos, err := listGitcodeRepos(cookie, harmonyOrg)
	if err != nil {
		// 401 / NOT_LOGIN_ERROR 说明 GitCode 会话过期。
		//
		// 这个 token 的有效期只有 24 小时左右（GITCODE_ACCESS_TOKEN 是
		// 一个 exp - iat = 24h 的 JWT），所以每天定时跑必然撞上。
		// 打成特定前缀，让调用方（runDaily）能识别并触发一次自动重登。
		//
		// 为什么不在这个函数里直接重登：
		//   LoginGitCodeAuto 走 config.GitCodeProfileDir()，那是进程级全局
		//   （见 hwcloud-account-context-leak）。RunHarmonyStar 是从无锁分支
		//   调进来的，全局账号没被设置，直接重登会写错账号的 profile。
		msg := err.Error()
		if strings.Contains(msg, "HTTP 401") || strings.Contains(msg, "NOT_LOGIN_ERROR") ||
			strings.Contains(msg, "420") {
			return nil, fmt.Errorf("%s%s", errGitCodeExpired, msg)
		}
		return nil, err
	}
	if len(repos) == 0 {
		return nil, fmt.Errorf("组织 %s 下没有仓库", harmonyOrg)
	}

	// 逐个查本账号维度的 starred，挑第一个真正没 star 的。
	//
	// 不能用「星数最少」猜：stargazers_count 是全局星数，与账号无关；
	// 对已 star 的仓库 POST /star 是幂等的（200 但不新增），
	// 于是永远核验不过。这是 2026-12-10 定位到的每日失败根因之一。
	//
	// 查询顺序按星数升序：案例仓里星数少的通常是新建的、更可能没 star 过，
	// 实测首个未 star 仓库排在第 3 个，平均 2-3 次查询就能命中，
	// 不必把 75 个仓库全查一遍（每个查询 ~0.3s）。
	//
	// 「组织介绍」（path=org-desc）不是案例仓，跳过。
	// 查询失败（网络抖动）不直接判死：记为跳过，继续看下一个。
	ordered := make([]gitcodeRepo, 0, len(repos))
	for _, r := range repos {
		if r.Name == "组织介绍" || strings.HasSuffix(strings.TrimSuffix(r.HTMLURL, "/"), "/org-desc") {
			continue
		}
		ordered = append(ordered, r)
	}
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Stars < ordered[j].Stars })

	var target *gitcodeRepo
	skipped := 0
	var lastErr error
	for i := range ordered {
		r := &ordered[i]
		starred, serr := gitcodeProjectStarred(cookie, r.ID)
		if serr != nil {
			// 401 说明 GitCode 会话过期 —— 立刻带上过期前缀返回，
			// 让上层触发一次自动重登（不要当成普通网络抖动跳过）。
			if strings.Contains(serr.Error(), "HTTP 401") {
				return nil, fmt.Errorf("%s%s", errGitCodeExpired, serr.Error())
			}
			lastErr = serr
			skipped++
			continue
		}
		if starred {
			continue
		}
		target = r
		break
	}
	if target == nil {
		if skipped > 0 && lastErr != nil {
			return nil, fmt.Errorf("查询仓库 star 状态失败: %v", lastErr)
		}
		// 全部案例仓都已 star —— 今天没有可新增的，但任务可能还没结算。
		// 直接触发一次核验，让华为云按现状判定（幂等）。
		chkDone, detail, cerr := checkHarmonyGitcodeStar(c)
		out := map[string]any{
			"task_key":  "gitcode-star",
			"already":   true,
			"reason":    "all_starred",
			"completed": chkDone,
			"check":     detail,
			"msg":       "候选仓库均已 Star，今日无可新增",
		}
		if cerr != nil {
			out["check_error"] = cerr.Error()
		}
		return out, nil
	}

	before := target.Stars
	st, raw, err := gitcodeCall(cookie,
		fmt.Sprintf("/api/v2/projects/%d/star", target.ID), http.MethodPost, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK && st != http.StatusCreated {
		// 401 也带过期前缀 —— 实测 token 过期时，仓库列表可能还能返回
		// （走的是未登录可见的公开数据），但 POST /star 会 401。
		// 只在 listGitcodeRepos 加判断会漏掉这种情况。
		if st == http.StatusUnauthorized {
			return nil, fmt.Errorf("%sstar 接口 HTTP %d: %s",
				errGitCodeExpired, st, harmonyClip(string(raw)))
		}
		return nil, fmt.Errorf("star 接口 HTTP %d: %s", st, harmonyClip(string(raw)))
	}
	var starResp struct {
		StarCount int `json:"star_count"`
	}
	_ = json.Unmarshal(raw, &starResp)

	// POST 成功后必须复查 starred：星数是全局值，可能本来就有别人在加，
	// 只有本账号的 starred 从 false 变 true 才算真的点上了。
	starOK := false
	if starredNow, serr := gitcodeProjectStarred(cookie, target.ID); serr == nil {
		starOK = starredNow
	} else {
		starOK = starResp.StarCount > before
	}

	out := map[string]any{
		"task_key":     "gitcode-star",
		"repo":         target.Name,
		"url":          target.HTMLURL,
		"stars_before": before,
		"stars_after":  starResp.StarCount,
		"star_ok":      starOK,
	}

	// 关键一步：触发华为云核验。
	//
	// 为什么要重试：华为云侧要先去 GitCode 拉一次 star 状态才能判定。
	// 刚 star 完立刻 check，它拉到的是旧数据，返回
	// missing:["org:harmony-practice-center"] —— 实测 daily 里连着跑
	// 就撞上过（日志显示「核验未通过」，但隔一会儿手工重跑就 success）。
	// 所以按退避重试几次，直到 completed 或明确失败。
	//
	// 注意：check 是幂等的（只是触发一次核验），重复调用不会重复发分。
	var chk struct {
		Completed      bool   `json:"completed"`
		AlreadyAwarded bool   `json:"already_awarded_today"`
		AwardStatus    string `json:"award_status"`
		Points         any    `json:"points"`
		Progress       struct {
			Matched []string `json:"matched"`
			Missing []string `json:"missing"`
			Failed  []string `json:"failed"`
		} `json:"progress"`
	}

	// 退避序列：等华为云把 GitCode 的状态同步过来，总共约 45 秒。
	// 再长就没意义了 —— daily 是串行跑的，不能为一个任务卡太久。
	backoff := []time.Duration{0, 5 * time.Second, 10 * time.Second, 15 * time.Second, 15 * time.Second}
	attempts := 0

	for i, wait := range backoff {
		if wait > 0 {
			time.Sleep(wait)
		}
		attempts = i + 1

		st, raw, err = c.call("/api/growth/tasks/gitcode-star/submit", http.MethodPost,
			map[string]any{"case_id": nil, "payload": map[string]any{"action": "check"}})
		if err != nil {
			out["check_error"] = err.Error()
			continue
		}
		if st != http.StatusOK {
			out["check_status"] = fmt.Sprintf("HTTP %d", st)
			out["check_detail"] = harmonyClip(string(raw))
			continue
		}

		chk = struct {
			Completed      bool   `json:"completed"`
			AlreadyAwarded bool   `json:"already_awarded_today"`
			AwardStatus    string `json:"award_status"`
			Points         any    `json:"points"`
			Progress       struct {
				Matched []string `json:"matched"`
				Missing []string `json:"missing"`
				Failed  []string `json:"failed"`
			} `json:"progress"`
		}{}
		if json.Unmarshal(raw, &chk) != nil {
			out["check_raw"] = harmonyClip(string(raw))
			continue
		}
		out["completed"] = chk.Completed
		out["award_status"] = chk.AwardStatus
		out["points"] = chk.Points
		out["already_awarded"] = chk.AlreadyAwarded
		out["matched"] = chk.Progress.Matched
		out["missing"] = chk.Progress.Missing
		out["failed"] = chk.Progress.Failed
		out["check_attempts"] = attempts

		if chk.Completed {
			return out, nil
		}
		// 有 failed 说明是真的失败（不是同步延迟），重试也没用。
		// 但若 Star 本身点成功了，仍标 pending_check —— 动作已完成，
		// 只是平台侧判定失败，交给上层按「待人工/待重试」处理，
		// 不能因为核验结果把已完成的 Star 动作重复执行（重复点=取消）。
		if len(chk.Progress.Failed) > 0 {
			if ok, _ := out["star_ok"].(bool); ok {
				out["pending_check"] = true
			}
			return out, nil
		}
	}

	out["check_attempts"] = attempts
	// Star 已经点上了，只是华为云侧还没同步完。
	// 标 pending_check 让上层按「动作完成、等结算」处理，不算失败。
	// 下次重跑开头的任务状态查询会直接判定完成，不会重复点。
	if ok, _ := out["star_ok"].(bool); ok {
		out["pending_check"] = true
	}
	return out, nil
}

// checkHarmonyGitcodeStar 触发一次华为云对 GitCode Star 的核验。
//
// external_check 类任务不会自动轮询，必须显式提交 action=check。
// 返回 (completed, 明细, 错误)；错误只代表调用失败，不代表任务未完成。
func checkHarmonyGitcodeStar(c *harmonyClient) (bool, map[string]any, error) {
	st, raw, err := c.call("/api/growth/tasks/gitcode-star/submit", http.MethodPost,
		map[string]any{"case_id": nil, "payload": map[string]any{"action": "check"}})
	if err != nil {
		return false, nil, err
	}
	if st != http.StatusOK {
		return false, map[string]any{"http_status": st, "raw": harmonyClip(string(raw))}, nil
	}
	var chk struct {
		Completed      bool   `json:"completed"`
		AlreadyAwarded bool   `json:"already_awarded_today"`
		AwardStatus    string `json:"award_status"`
		Points         any    `json:"points"`
		Progress       struct {
			Matched []string `json:"matched"`
			Missing []string `json:"missing"`
			Failed  []string `json:"failed"`
		} `json:"progress"`
	}
	if err := json.Unmarshal(raw, &chk); err != nil {
		return false, map[string]any{"raw": harmonyClip(string(raw))}, nil
	}
	return chk.Completed, map[string]any{
		"completed":       chk.Completed,
		"already_awarded": chk.AlreadyAwarded,
		"award_status":    chk.AwardStatus,
		"points":          chk.Points,
		"matched":         chk.Progress.Matched,
		"missing":         chk.Progress.Missing,
		"failed":          chk.Progress.Failed,
	}, nil
}

// IsGitCodeExpired 判断错误是否为 GitCode 会话过期。
//
// 调用方（web 层的 runDaily）据此决定要不要触发一次自动重登。
// 用前缀判定而不是匹配上游文案：401 / NOT_LOGIN_ERROR / 420 都可能变，
// 但我们自己加的前缀不会变。
func IsGitCodeExpired(err error) bool {
	return err != nil && strings.Contains(err.Error(), errGitCodeExpired)
}
