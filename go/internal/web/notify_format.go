package web

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// 推送正文格式（2026-12-10 用户指定样式）：
//
//	【hwcloud】一键日常
//	────────────
//	🟢 执行成功｜耗时 5m45s
//
//	账号：demo-user
//	手机：138******00
//	积分：1000 → 1100（+100）
//
//	📌 任务明细
//	✅ 签到　　　 +10
//	✅ DevSpace　 +30
//	...
//	────────────
//	⏰ 完成：12-10 08:06
//
// 设计要点：
//   - 标题只写任务名，状态放在正文第一行（微信通知栏也能一眼看到）
//   - 积分用「执行前 → 执行后（+增量）」，执行前取 runDaily/runWeekly 开头
//     现查的总分，比只报当前值更有信息量
//   - 任务明细逐条列出，成功的带分值；跳过的如实写「已跳过」
//   - 待人工用 ⚠️，真失败用 ❌，不和上游故障混为一谈

const pushSep = "────────────"

// notifyStep 是推送里的一条任务明细。
type notifyStep struct {
	Name   string
	OK     bool
	Manual bool
	Msg    string
}

// notifyAccount 是推送里的一个账号块。
type notifyAccount struct {
	ID             string
	Username       string
	Phone          string
	OK             bool
	Msg            string
	PointsBefore   int
	PointsBeforeOK bool
	PointsAfter    int
	PointsAfterOK  bool
	Steps          []notifyStep
}

// buildPushText 生成标题与正文。
func (s *Server) buildPushText(n *jobNotify) (string, string) {
	accounts := s.collectNotifyAccounts(n)
	title := "【hwcloud】" + taskLabel(n.Name)

	failed := resultFailed(n.Result) || n.ErrMsg != ""
	manualN := 0
	for _, a := range accounts {
		for _, st := range a.Steps {
			if !st.OK && st.Manual {
				manualN++
			}
		}
	}

	icon, status := "🟢", "执行成功"
	if failed {
		icon, status = "🔴", "执行失败"
	} else if manualN > 0 {
		icon = "🟡"
		status = fmt.Sprintf("执行成功（%d 项待人工）", manualN)
	}

	var b strings.Builder
	// 正文不重复标题：PushPlus 自己会把 title 显示在消息顶部，
	// 这里从分隔线开始，和用户给的样例完全一致。
	b.WriteString(pushSep)
	b.WriteString(LF)
	fmt.Fprintf(&b, "%s %s｜耗时 %s", icon, status, n.Elapsed.Round(time.Second))
	b.WriteString(LF)
	b.WriteString(LF)

	for i, a := range accounts {
		if i > 0 {
			b.WriteString(LF)
		}
		b.WriteString(formatNotifyAccount(a))
		b.WriteString(LF)
	}

	b.WriteString(pushSep)
	b.WriteString(LF)
	fmt.Fprintf(&b, "⏰ 完成：%s", time.Now().Format("01-02 15:04"))
	return title, b.String()
}

// collectNotifyAccounts 从任务结果里还原「每个账号」的推送数据。
//
// 单账号任务直接读 Result 顶层的 points_before/points_after/steps；
// 批量任务读 Result["accounts"]（面板批量与定时脚本都按这个结构聚合）。
// 取不到执行前积分时不硬编 0，正文显示「—」。
func (s *Server) collectNotifyAccounts(n *jobNotify) []notifyAccount {
	if n == nil {
		return nil
	}
	if n.Account != batchAllID {
		a := notifyAccount{ID: n.Account, OK: !resultFailed(n.Result)}
		a.Msg = n.ErrMsg
		if acc, ok := s.store.Get(n.Account); ok {
			a.Username = acc.Username
			a.Phone = acc.Phone
		}
		if n.Result != nil {
			if v, ok := anyIntValue(n.Result, "points_before"); ok {
				a.PointsBefore, a.PointsBeforeOK = v, true
			}
			if v, ok := anyIntValue(n.Result, "points_after"); ok {
				a.PointsAfter, a.PointsAfterOK = v, true
			}
			a.Steps = parseNotifySteps(n.Result["steps"])
		}
		if !a.PointsAfterOK {
			if pts, ok := s.beansForNotify(n.Account); ok {
				a.PointsAfter, a.PointsAfterOK = pts, true
			}
		}
		return []notifyAccount{a}
	}

	var accounts []notifyAccount
	if n.Result != nil {
		if raw, err := json.Marshal(n.Result["accounts"]); err == nil {
			var rows []map[string]any
			if json.Unmarshal(raw, &rows) == nil {
				for _, r := range rows {
					a := notifyAccount{}
					a.ID, _ = r["id"].(string)
					a.OK, _ = r["ok"].(bool)
					a.Msg, _ = r["msg"].(string)
					a.Username, _ = r["username"].(string)
					a.Phone, _ = r["phone"].(string)
					if v, ok := anyIntValue(r, "points_before"); ok {
						a.PointsBefore, a.PointsBeforeOK = v, true
					}
					if v, ok := anyIntValue(r, "points_after"); ok {
						a.PointsAfter, a.PointsAfterOK = v, true
					}
					// 面板批量写 step_details；定时脚本直接带 runDaily 的 steps。
					a.Steps = parseNotifySteps(r["step_details"])
					if len(a.Steps) == 0 {
						a.Steps = parseNotifySteps(r["steps"])
					}
					if a.Username == "" || a.Phone == "" {
						if acc, ok := s.store.Get(a.ID); ok {
							if a.Username == "" {
								a.Username = acc.Username
							}
							if a.Phone == "" {
								a.Phone = acc.Phone
							}
						}
					}
					accounts = append(accounts, a)
				}
			}
		}
	}
	// 结果里没有账号清单（旧版脚本/单条结果）：退回全部账号，
	// 至少把积分报出来，不让推送变成空白。
	if len(accounts) == 0 {
		for _, acc := range s.store.List() {
			accounts = append(accounts, notifyAccount{
				ID: acc.ID, Username: acc.Username, Phone: acc.Phone,
				OK: !resultFailed(n.Result),
			})
		}
	}
	for i := range accounts {
		if accounts[i].PointsAfterOK {
			continue
		}
		if pts, ok := s.beansForNotify(accounts[i].ID); ok {
			accounts[i].PointsAfter, accounts[i].PointsAfterOK = pts, true
		}
	}
	return accounts
}

// formatNotifyAccount 生成单个账号块。
func formatNotifyAccount(a notifyAccount) string {
	var b strings.Builder
	name := a.Username
	if name == "" {
		// 没有用户名时不要把完整手机号写进「账号」行。
		if a.Phone != "" {
			name = maskPhone(a.Phone)
		} else {
			name = a.ID
		}
	}
	fmt.Fprintf(&b, "账号：%s", name)
	b.WriteString(LF)
	if a.Phone != "" {
		fmt.Fprintf(&b, "手机：%s", maskPhone(a.Phone))
		b.WriteString(LF)
	}
	b.WriteString(pointsNotifyLine(a))
	b.WriteString(LF)

	if len(a.Steps) > 0 {
		b.WriteString(LF)
		b.WriteString("📌 任务明细")
		b.WriteString(LF)
		for _, st := range a.Steps {
			b.WriteString(formatNotifyStep(st))
			b.WriteString(LF)
		}
	} else if a.Msg != "" {
		b.WriteString(LF)
		b.WriteString(clipStr(a.Msg, 100))
		b.WriteString(LF)
	}
	return strings.TrimRight(b.String(), LF)
}

// formatNotifyStep 生成一条任务明细。
func formatNotifyStep(st notifyStep) string {
	icon := "✅"
	if !st.OK {
		if st.Manual {
			icon = "⚠️"
		} else {
			icon = "❌"
		}
	}
	val := strings.TrimSpace(st.Msg)
	if st.OK {
		if p := plusPointsText(val); p != "" {
			// 步骤自己带 +N（签到/鸿蒙浏览/鸿蒙Star 等）
		} else if strings.Contains(val, "跳过") || val == "今日已签到" {
			// 已完成跳过：不显示分值，避免误以为本轮又加了一次
		} else if p := stepPointValue(st.Name); p > 0 {
			val = fmt.Sprintf("+%d", p)
		}
	}
	if val == "" {
		if st.OK {
			val = "完成"
		} else {
			val = "未完成"
		}
	}
	return fmt.Sprintf("%s %s%s", icon, padDisplay(st.Name, 12), val)
}

// pointsNotifyLine 生成「积分：1000 → 1100（+100）」。
func pointsNotifyLine(a notifyAccount) string {
	switch {
	case a.PointsBeforeOK && a.PointsAfterOK:
		delta := a.PointsAfter - a.PointsBefore
		sign := "+"
		if delta < 0 {
			sign = ""
		}
		return fmt.Sprintf("积分：%d → %d（%s%d）", a.PointsBefore, a.PointsAfter, sign, delta)
	case a.PointsAfterOK:
		return fmt.Sprintf("积分：— → %d", a.PointsAfter)
	case a.PointsBeforeOK:
		return fmt.Sprintf("积分：%d → —", a.PointsBefore)
	}
	return "积分：—"
}

// stepPointValue 是各步骤的分值（用于任务明细展示）。
//
// 只在步骤确实本轮成功、且没有自带 +N 时使用；跳过的步骤不显示分值。
func stepPointValue(name string) int {
	switch name {
	case "签到":
		return 10
	case "DevSpace":
		return 30
	case "发文章":
		return 60
	case "鸿蒙浏览案例":
		return 10
	case "鸿蒙Star":
		return 30
	case "AI云原生实践":
		return 30
	case "云实验":
		return 50
	case "提Issue":
		return 60
	case "Star仓库":
		return 50
	case "Star Grape":
		return 50
	case "开发者赛事":
		return 100
	case "鸿蒙每周实践":
		return 100
	case "ICT创新赛":
		return 350
	case "AI云原生提Issue":
		return 60
	case "作品发布":
		return 200
	}
	return 0
}

// parseNotifySteps 兼容两种来源：
//   - 面板进程内：[]map[string]any
//   - CLI/JSON 解码后：[]any（元素是 map[string]any）
func parseNotifySteps(raw any) []notifyStep {
	var out []notifyStep
	add := func(m map[string]any) {
		if m == nil {
			return
		}
		st := notifyStep{}
		st.Name, _ = m["name"].(string)
		st.OK, _ = m["ok"].(bool)
		st.Msg, _ = m["msg"].(string)
		if d, ok := m["detail"].(map[string]any); ok {
			if v, ok := d["need_manual"].(bool); ok && v {
				st.Manual = true
			}
		}
		if st.Name == "" {
			return
		}
		out = append(out, st)
	}
	switch v := raw.(type) {
	case []map[string]any:
		for _, m := range v {
			add(m)
		}
	case []any:
		for _, it := range v {
			if m, ok := it.(map[string]any); ok {
				add(m)
			}
		}
	}
	return out
}

// anyIntValue 从 map 里取整数，兼容 int / int64 / float64 / json.Number。
func anyIntValue(m map[string]any, key string) (int, bool) {
	switch v := m[key].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n), true
		}
	}
	return 0, false
}

// plusPointsText 判断 msg 是否就是「+N」，是则原样返回。
func plusPointsText(msg string) string {
	t := strings.TrimSpace(msg)
	if len(t) < 2 || t[0] != '+' {
		return ""
	}
	for _, r := range t[1:] {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return t
}

// maskPhone 把手机号变成 138******00 的形状。
func maskPhone(p string) string {
	r := []rune(strings.TrimSpace(p))
	if len(r) < 7 {
		return p
	}
	return string(r[:3]) + "******" + string(r[len(r)-2:])
}

// padDisplay 按显示宽度补空格（中文/emoji 算 2 列）。
func padDisplay(s string, width int) string {
	w := 0
	for _, r := range s {
		if r > 127 {
			w += 2
		} else {
			w++
		}
	}
	if w >= width {
		return s + " "
	}
	return s + strings.Repeat(" ", width-w)
}
