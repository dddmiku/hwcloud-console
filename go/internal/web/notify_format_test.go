package web

import (
	"strings"
	"testing"
)

// 2026-12-10 用户指定推送样式的回归测试。
func TestNotifyFormatAccountBlock(t *testing.T) {
	a := notifyAccount{
		ID: "13800000000", Username: "demo-user", Phone: "13800000000",
		OK:             true,
		PointsBefore:   1000,
		PointsBeforeOK: true,
		PointsAfter:    1100,
		PointsAfterOK:  true,
		Steps: []notifyStep{
			{Name: "签到", OK: true, Msg: "签到成功 +10"},
			{Name: "DevSpace", OK: true, Msg: "已体验"},
			{Name: "鸿蒙Star", OK: true, Msg: "+30"},
			{Name: "鸿蒙每周实践", OK: false, Manual: true, Msg: "环境未就绪"},
		},
	}
	got := formatNotifyAccount(a)
	want := []string{
		"账号：demo-user",
		"手机：138******00",
		"积分：1000 → 1100（+100）",
		"📌 任务明细",
		"✅ 签到",
		"✅ DevSpace",
		"✅ 鸿蒙Star",
		"⚠️ 鸿蒙每周实践",
	}
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Fatalf("缺少 %q，实际:\n%s", w, got)
		}
	}
	if strings.Contains(got, "13800000000") {
		t.Fatal("完整手机号不应出现在推送里")
	}
	if !strings.Contains(got, "+10") || !strings.Contains(got, "+30") {
		t.Fatalf("步骤分值缺失:\n%s", got)
	}
}

func TestNotifyFormatMaskPhone(t *testing.T) {
	cases := map[string]string{
		"13812345600": "138******00",
		"138******00": "138******00",
		"123":         "123",
	}
	for in, want := range cases {
		if got := maskPhone(in); got != want {
			t.Fatalf("maskPhone(%q)=%q want %q", in, got, want)
		}
	}
}

func TestNotifyFormatParseSteps(t *testing.T) {
	raw := []any{
		map[string]any{"name": "签到", "ok": true, "msg": "+10"},
		map[string]any{"name": "ICT创新赛", "ok": false, "msg": "需实名", "detail": map[string]any{"need_manual": true}},
	}
	steps := parseNotifySteps(raw)
	if len(steps) != 2 {
		t.Fatalf("steps=%d", len(steps))
	}
	if !steps[0].OK || steps[0].Name != "签到" {
		t.Fatalf("step0=%+v", steps[0])
	}
	if !steps[1].Manual {
		t.Fatalf("need_manual 未解析: %+v", steps[1])
	}
}
