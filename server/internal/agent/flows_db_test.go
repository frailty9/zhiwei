package agent

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zhiwei/db/migrations"
	"zhiwei/internal/channel"
	"zhiwei/internal/kb"
	"zhiwei/internal/llm"
	"zhiwei/internal/settings"
	"zhiwei/internal/store"
)

// 端到端流程测试：真实 PostgreSQL（ZHIWEI_TEST_DSN）+ 假 LLM + 假渠道。

// fakeLLM 按 system / user 内容分辨调用类型并返回预设输出，同时记录每次请求。
type fakeLLM struct {
	mu    sync.Mutex
	reqs  []llm.Request
	reply func(req llm.Request) string
	tools func(req llm.Request) []llm.ToolCall
	// fail 非 nil 且返回错误时本次调用失败（模拟上游拒收）
	fail func(req llm.Request) error
}

func (f *fakeLLM) Chat(_ context.Context, req llm.Request) (llm.Response, error) {
	f.mu.Lock()
	req.Messages = append([]llm.Message(nil), req.Messages...) // 调用方之后会改写自己的切片
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	if f.fail != nil {
		if err := f.fail(req); err != nil {
			return llm.Response{Usage: llm.Usage{InputTokens: 10}}, err
		}
	}
	if f.tools != nil {
		if calls := f.tools(req); len(calls) > 0 {
			return llm.Response{ToolCalls: calls}, nil
		}
	}
	return llm.Response{Content: f.reply(req), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, CacheReadTokens: 60, CacheWriteTokens: 5}}, nil
}

func (f *fakeLLM) Model() string { return "fake" }

func (f *fakeLLM) count(substr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.reqs {
		if strings.Contains(r.System, substr) {
			n++
		}
	}
	return n
}

// fakeAdapter 记录发出的消息、入群审批与治理动作。name 为空时冒充 QQ。
type fakeAdapter struct {
	mu      sync.Mutex
	name    string
	sent    []channel.Outbound
	reviews []bool
	// actions 治理调用轨迹：delete:msg / mute:user / ban:user / unrestrict:user
	actions []string
}

func (a *fakeAdapter) Name() string {
	if a.name != "" {
		return a.name
	}
	return channel.QQBot
}
func (a *fakeAdapter) record(s string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.actions = append(a.actions, s)
}
func (a *fakeAdapter) DeleteMessage(_ context.Context, _, id string) error {
	a.record("delete:" + id)
	return nil
}
func (a *fakeAdapter) MuteMember(_ context.Context, _, u string, _ time.Time) error {
	a.record("mute:" + u)
	return nil
}
func (a *fakeAdapter) BanMember(_ context.Context, _, u string) error {
	a.record("ban:" + u)
	return nil
}
func (a *fakeAdapter) Unrestrict(_ context.Context, _, u string) error {
	a.record("unrestrict:" + u)
	return nil
}
func (a *fakeAdapter) acts() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.actions...)
}
func (a *fakeAdapter) Start(context.Context, channel.Handler) error { return nil }
func (a *fakeAdapter) Stop()                                        {}
func (a *fakeAdapter) Status() channel.Status                       { return channel.Status{} }
func (a *fakeAdapter) Send(_ context.Context, out channel.Outbound) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, out)
	return nil
}
func (a *fakeAdapter) ReviewJoin(_ context.Context, _, _ string, _ channel.JoinRequest, approve bool, _ string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reviews = append(a.reviews, approve)
	return nil
}

func (a *fakeAdapter) texts() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, s := range a.sent {
		out = append(out, s.Text)
	}
	return out
}

type harness struct {
	o   *Orchestrator
	st  *store.Store
	llm *fakeLLM
	ad  *fakeAdapter
	cfg settings.All
}

// waitUntil 等后台 goroutine 把结果落下来（最多 5 秒），超时时报出等的是什么。
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待超时：%s", what)
}

func newHarness(t *testing.T, reply func(llm.Request) string) *harness {
	t.Helper()
	dsn := os.Getenv("ZHIWEI_TEST_DSN")
	if dsn == "" {
		t.Skip("未设置 ZHIWEI_TEST_DSN，跳过数据库测试")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if _, err := st.Pool().Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, st.Pool(), migrations.PG, migrations.PGDir); err != nil {
		t.Fatal(err)
	}
	ad := &fakeAdapter{}
	reg := channel.NewRegistry()
	reg.Replace(ctx, []channel.Adapter{ad}, nil)
	cfg := settings.Defaults()
	cfg.Setup.Completed = true
	cfg.Agent.AckEnabled = false
	idx := kb.NewIndex(st)
	o := NewOrchestrator(st, reg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f := &fakeLLM{reply: reply}
	o.cfg, o.index, o.brain = cfg, idx, NewBrain(f, idx, cfg, nil, nil)
	return &harness{o: o, st: st, llm: f, ad: ad, cfg: cfg}
}

func (h *harness) groupMsg(t *testing.T, user, role, text, msgID string, at time.Time) {
	t.Helper()
	_, err := h.st.Pool().Exec(context.Background(), `INSERT INTO group_messages (channel, chat_id, user_id, user_name, role, content, platform_msg_id, created_at)
		VALUES ('qqbot', 'G1', $1, $1, $2, $3, $4, $5)`, user, role, text, msgID, at)
	if err != nil {
		t.Fatal(err)
	}
}

func TestProactiveFlow(t *testing.T) {
	h := newHarness(t, func(req llm.Request) string {
		if strings.Contains(req.System, "分诊员") {
			if strings.Contains(req.Messages[0].Content, `"message_id":"m3"}`) {
				return `{"answer": false}`
			}
			return `{"answer": true}`
		}
		return "在控制台的令牌页面创建 API Key。"
	})
	ctx := context.Background()
	chat := store.ChatRef{Channel: "qqbot", ChatType: "group", ChatID: "G1"}
	cfg := h.cfg
	cfg.Proactive = settings.Proactive{Enabled: true, SilenceSec: 60, ScanSec: 1, MaxPerScan: 2}

	// 冷启动：第一次扫描只建游标，不补位
	h.groupMsg(t, "U0", "member", "上线前的旧问题怎么办", "m0", time.Now().Add(-10*time.Minute))
	if err := h.o.proactiveChat(ctx, cfg, chat); err != nil {
		t.Fatal(err)
	}
	if len(h.ad.texts()) != 0 {
		t.Fatalf("cold start must not reply, sent %v", h.ad.texts())
	}
	// 把游标拨回 5 分钟前，模拟之后来了新消息
	_ = h.st.SetCursor(ctx, "proactive:qqbot:G1", time.Now().Add(-5*time.Minute))
	old := time.Now().Add(-2 * time.Minute)
	h.groupMsg(t, "U3", "member", "怎么充值", "m4", old)
	h.groupMsg(t, "A1", "admin", "充值在充值页", "m5", old.Add(10*time.Second)) // 管理员在 U3 之后发过言 → 抑制 U3
	h.groupMsg(t, "U1", "member", "API Key 在哪里创建", "m1", old.Add(20*time.Second))
	h.groupMsg(t, "U1", "member", "找了半天", "m2", old.Add(21*time.Second))
	h.groupMsg(t, "U2", "member", "哈哈哈", "m3", old.Add(22*time.Second))
	h.groupMsg(t, "U4", "member", "刚问的", "m6", time.Now()) // 还在静默期内

	if err := h.o.proactiveChat(ctx, cfg, chat); err != nil {
		t.Fatal(err)
	}
	sent := h.ad.texts()
	if len(sent) != 1 || !strings.Contains(sent[0], "令牌页面") {
		t.Fatalf("expected exactly one proactive reply to U1, got %v", sent)
	}
	if h.ad.sent[0].ReplyTo != "m2" {
		t.Fatalf("reply should quote the user's latest message, got %q", h.ad.sent[0].ReplyTo)
	}
	// U1 的两条合并成一个问题；U2 被分诊拒绝；U3 被管理员发言抑制（不调分诊）
	if n := h.llm.count("分诊员"); n != 2 {
		t.Fatalf("judge calls = %d, want 2 (U1, U2)", n)
	}
	replies, _ := h.st.ListProactiveReplies(ctx, 10)
	if len(replies) != 1 || replies[0].UserID != "U1" || replies[0].Question != "API Key 在哪里创建\n找了半天" {
		t.Fatalf("records = %+v", replies)
	}
	conv, err := h.st.ConversationByKey(ctx, "qqbot", "G1", "U1")
	if err != nil {
		t.Fatal(err)
	}
	msgs, _ := h.st.RecentMessages(ctx, conv.ID, time.Time{}, 10)
	if len(msgs) != 3 {
		t.Fatalf("conversation should hold 2 questions + 1 reply, got %d", len(msgs))
	}
	judge, answer := lastUser(h.llm.reqs[0]), lastUser(h.llm.reqs[1])
	if groupJSON(judge.Content) != groupJSON(answer.Content) || !strings.Contains(groupJSON(judge.Content), "刚问的") {
		t.Fatalf("主动判断与作答应共享含后续发言的背景：%s / %s", judge.Content, answer.Content)
	}
	for _, prompt := range []string{judge.Content, answer.Content} {
		if strings.Count(prompt, "API Key 在哪里创建") != 1 || strings.Count(prompt, "找了半天") != 1 ||
			!strings.Contains(prompt, `"message_id":"m2"`) {
			t.Fatalf("聚合后的问题应恰好出现一次并指向 U1 的最后一条：%s", prompt)
		}
	}
	// 再扫一遍：游标已推进，不重复补位
	if err := h.o.proactiveChat(ctx, cfg, chat); err != nil {
		t.Fatal(err)
	}
	if len(h.ad.texts()) != 1 {
		t.Fatalf("second scan must not reply again, sent %v", h.ad.texts())
	}
}

func TestProactiveWithSkill(t *testing.T) {
	ctx := context.Background()
	chat := store.ChatRef{Channel: channel.QQBot, ChatType: channel.ChatGroup, ChatID: "G1"}
	const guide = "请提供对应的请求详情，记得遮挡密钥。"
	const body = "优先收集脱敏后的请求详情。"
	h := newHarness(t, func(req llm.Request) string {
		if strings.Contains(req.System, "分诊员") {
			return `{"answer":true}`
		}
		return guide
	})
	k := store.Skill{Name: "troubleshoot", Description: "掉线排查", Enabled: true,
		Content: "---\nname: troubleshoot\ndescription: 掉线排查\n---\n" + body}
	if err := h.st.SaveSkill(ctx, &k, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.o.ReloadSkills(ctx); err != nil {
		t.Fatal(err)
	}
	h.llm.tools = func(req llm.Request) []llm.ToolCall {
		if len(req.Tools) == 0 || len(req.Messages) != 1 {
			return nil
		}
		return []llm.ToolCall{{ID: "read1", Name: "read_skill", Arguments: `{"name":"troubleshoot"}`}}
	}
	now := time.Now()
	if err := h.st.SetCursor(ctx, proactiveCursorPrefix+chat.Key(), now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	h.groupMsg(t, "A", "member", "客户端已说明", "before", now.Add(-11*time.Minute))
	h.groupMsg(t, "A", "member", "怎么老是掉线？", "m1", now.Add(-5*time.Minute))
	if err := h.o.proactiveChat(ctx, h.cfg, chat); err != nil {
		t.Fatal(err)
	}
	if sent := h.ad.texts(); len(sent) != 1 || sent[0] != guide || len(h.llm.reqs) != 3 {
		t.Fatalf("预期分诊、读取技能、生成引导，收到 %d 次请求，发送 %v", len(h.llm.reqs), sent)
	}
	judge, first, final := h.llm.reqs[0], h.llm.reqs[1], h.llm.reqs[2]
	if !strings.Contains(judge.System, "troubleshoot：掉线排查") || strings.Contains(judge.System, body) ||
		strings.Contains(first.System, body) || toolNames(first.Tools) != "kb_search,read_skill" ||
		!strings.Contains(lastUser(first).Content, "补充请求") ||
		!strings.Contains(groupJSON(lastUser(first).Content), "客户端已说明") ||
		groupJSON(lastUser(first).Content) != groupJSON(lastUser(judge).Content) {
		t.Fatal("分诊应看到技能目录，推理应拥有全部只读工具并复用群背景")
	}
	if got := final.Messages[len(final.Messages)-1]; got.Role != llm.RoleTool || got.Content != body {
		t.Fatalf("模型应实际收到所选技能正文：%+v", got)
	}

}

func TestProactiveModelCanStaySilent(t *testing.T) {
	h := newHarness(t, func(req llm.Request) string {
		if strings.Contains(req.System, "分诊员") {
			return `{"answer":true}`
		}
		return NoAnswer
	})
	ctx := context.Background()
	chat := store.ChatRef{Channel: channel.QQBot, ChatType: channel.ChatGroup, ChatID: "G1"}
	now := time.Now()
	if err := h.st.SetCursor(ctx, proactiveCursorPrefix+chat.Key(), now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	h.groupMsg(t, "A", "member", "我找找", "waiting", now.Add(-5*time.Minute))
	if err := h.o.proactiveChat(ctx, h.cfg, chat); err != nil {
		t.Fatal(err)
	}
	if len(h.llm.reqs) != 2 || len(h.ad.texts()) != 0 {
		t.Fatal("分诊放行后，回答模型仍可选择静默")
	}
}

func TestProactiveStaffIntervenesDuringRun(t *testing.T) {
	var h *harness
	h = newHarness(t, func(req llm.Request) string {
		if strings.Contains(req.System, "分诊员") {
			return `{"answer":true}`
		}
		h.groupMsg(t, "staff", "admin", "我来看一下", "staff1", time.Now())
		return "在控制台创建令牌。"
	})
	ctx := context.Background()
	chat := store.ChatRef{Channel: channel.QQBot, ChatType: channel.ChatGroup, ChatID: "G1"}
	now := time.Now()
	if err := h.st.SetCursor(ctx, proactiveCursorPrefix+chat.Key(), now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	h.groupMsg(t, "A", "member", "如何创建令牌", "q1", now.Add(-5*time.Minute))
	if err := h.o.proactiveChat(ctx, h.cfg, chat); err != nil {
		t.Fatal(err)
	}
	if len(h.llm.reqs) != 2 || len(h.ad.texts()) > 0 {
		t.Fatal("推理期间管理员已介入，应取消主动回复")
	}
}

func TestProactiveWithoutHistory(t *testing.T) {
	h := newHarness(t, func(req llm.Request) string {
		if strings.Contains(req.System, "分诊员") {
			return `{"answer":true}`
		}
		return "请在控制台创建令牌。"
	})
	cfg := h.cfg
	cfg.Agent.HistoryLimit = 0
	ctx := context.Background()
	chat := store.ChatRef{Channel: channel.QQBot, ChatType: channel.ChatGroup, ChatID: "G1"}
	now := time.Now()
	h.groupMsg(t, "B", "member", "本轮以外的群发言", "context", now.Add(-3*time.Minute))
	if err := h.st.SetCursor(ctx, proactiveCursorPrefix+chat.Key(), now.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	h.groupMsg(t, "A", "member", "如何创建令牌", "question", now.Add(-90*time.Second))
	cfg.Proactive.SilenceSec = 60

	if err := h.o.proactiveChat(ctx, cfg, chat); err != nil {
		t.Fatal(err)
	}
	if len(h.llm.reqs) != 2 || len(h.ad.texts()) != 1 {
		t.Fatalf("关闭历史后仍应执行主动判断和回答，实际 %d 次请求，回复 %v", len(h.llm.reqs), h.ad.texts())
	}
	for _, req := range h.llm.reqs {
		raw := lastUser(req).Content
		if groupJSON(raw) != "" || strings.Contains(raw, "本轮以外的群发言") || !strings.Contains(raw, "如何创建令牌") {
			t.Fatalf("关闭历史后主动回复应只使用候选问题：%s", raw)
		}
	}
}

func TestReflectFlow(t *testing.T) {
	h := newHarness(t, func(req llm.Request) string {
		switch {
		case strings.Contains(req.System, "知识运营助手"):
			return `{"items":[{"question":"怎么充值","answer":"控制台充值页","effective":true,"faq":"充值方法：在控制台的充值页面选择金额并完成支付，一般 1 分钟内到账。"},
				{"question":"在吗","answer":"在","effective":false,"faq":"在"}]}`
		case strings.Contains(req.System, "整理助手"):
			return `{"items":[{"faq":"充值：控制台充值页选择金额支付，一般 1 分钟内到账；未到账请刷新。"}]}`
		}
		return ""
	})
	ctx := context.Background()
	chat := store.ChatRef{Channel: "qqbot", ChatType: "group", ChatID: "G1"}
	base := time.Now().Add(-30 * time.Minute)
	h.groupMsg(t, "U1", "member", "怎么充值", "m1", base)
	h.groupMsg(t, "A1", "owner", "在控制台的充值页面选择金额支付就行，一般 1 分钟内到账", "m2", base.Add(time.Minute))
	h.groupMsg(t, "U1", "member", "好的谢谢", "m3", base.Add(2*time.Minute))

	if err := h.o.reflectChat(ctx, h.cfg, chat); err != nil {
		t.Fatal(err)
	}
	entries, _ := h.st.ListReflections(ctx, store.ReflectApproved, 10)
	if len(entries) != 1 || !strings.Contains(entries[0].FAQ, "充值方法") {
		t.Fatalf("entries = %+v", entries)
	}
	// 沉淀立即进入检索
	if hits := h.o.kbIndex().Search(ctx, "怎么充值", 3); len(hits) == 0 || hits[0].ReflectionID != entries[0].ID {
		t.Fatalf("reflection should be searchable, hits = %+v", hits)
	}
	// 再提炼同样内容：判重，不新增
	_ = h.st.SetCursor(ctx, "reflect:qqbot:G1", base.Add(-time.Minute))
	if err := h.o.reflectChat(ctx, h.cfg, chat); err != nil {
		t.Fatal(err)
	}
	if entries, _ = h.st.ListReflections(ctx, store.ReflectApproved, 10); len(entries) != 1 {
		t.Fatalf("duplicate must be skipped, entries = %d", len(entries))
	}
	// 区间内无客服发言：不调模型，直接推进
	calls := h.llm.count("知识运营助手")
	_ = h.st.SetCursor(ctx, "reflect:qqbot:G1", base.Add(5*time.Minute))
	if err := h.o.reflectChat(ctx, h.cfg, chat); err != nil {
		t.Fatal(err)
	}
	if h.llm.count("知识运营助手") != calls {
		t.Fatal("no staff message → no LLM call")
	}

	// 整理：两条近义条目合并为一条
	r2 := store.Reflection{FAQ: "充值到账时间：一般 1 分钟内"}
	_ = h.st.AddReflection(ctx, &r2)
	cfg := h.cfg
	cfg.Reflect.CompactMinEntries = 2
	msg, err := h.o.compactReflections(ctx, cfg)
	if err != nil || !strings.Contains(msg, "2 → 1") {
		t.Fatalf("compact = %q %v", msg, err)
	}
	entries, _ = h.st.ListReflections(ctx, store.ReflectApproved, 10)
	if len(entries) != 1 || !entries[0].Compacted {
		t.Fatalf("after compact = %+v", entries)
	}

	// 升格：编造的 id 被忽略，真实 id 升格为知识库文档
	id := entries[0].ID
	h.llm.reply = func(req llm.Request) string {
		return strings.ReplaceAll(`{"decisions":[{"id":999,"promote":true},{"id":%ID%,"promote":true}]}`, "%ID%", strconv.FormatInt(id, 10))
	}
	msg, err = h.o.promoteReview(ctx, cfg)
	if err != nil || !strings.Contains(msg, "升格 #") {
		t.Fatalf("promote = %q %v", msg, err)
	}
	r, _ := h.st.Reflection(ctx, id)
	if r.Status != store.ReflectPromoted || r.PromotedDocID == nil {
		t.Fatalf("promoted = %+v", r)
	}
	docs, _ := h.st.ListKBDocuments(ctx)
	if len(docs) != 1 || docs[0].ChunkCount == 0 {
		t.Fatalf("docs = %+v", docs)
	}
}

func TestWelcomeAndJoinReview(t *testing.T) {
	h := newHarness(t, func(llm.Request) string { return "" })
	ctx := context.Background()
	cfg := h.cfg
	cfg.Welcome.Enabled = true
	h.o.welcome(ctx, cfg, channel.Inbound{Kind: channel.KindMemberJoin, Channel: channel.QQBot, ChatType: channel.ChatGroup, ChatID: "G1", SenderID: "U9"})
	if sent := h.ad.texts(); len(sent) != 1 || !strings.Contains(sent[0], `<qqbot-at-user id="U9" /> 你好`) ||
		h.ad.sent[0].ReplyTo != "" || h.ad.sent[0].Format != channel.FormatQQMarkdown {
		t.Fatalf("welcome = %v", sent)
	}

	// 核对接口不可达 → 留给管理员，不审批
	cfg.JoinReview.Enabled = true
	cfg.JoinReview.CheckURL = "http://127.0.0.1:1/check"
	h.o.reviewJoin(cfg, channel.Inbound{Kind: channel.KindJoinRequest, Channel: channel.QQBot, ChatType: channel.ChatGroup, ChatID: "G1",
		SenderID: "U8", SenderName: "小光", JoinRequest: &channel.JoinRequest{RequestID: "R1", Answer: "ID: Ab12Cd34Ef"}})
	// 没填答案 → 直接拒绝
	h.o.reviewJoin(cfg, channel.Inbound{Kind: channel.KindJoinRequest, Channel: channel.QQBot, ChatType: channel.ChatGroup, ChatID: "G1",
		SenderID: "U7", JoinRequest: &channel.JoinRequest{RequestID: "R2"}})
	if len(h.ad.reviews) != 1 || h.ad.reviews[0] {
		t.Fatalf("reviews = %v, want one decline", h.ad.reviews)
	}
	list, _, _ := h.st.ListJoinRequests(ctx, 1, 20)
	if len(list) != 2 || list[1].Decision != store.JoinPending || list[1].ExtractedID != "Ab12Cd34Ef" || list[0].Decision != store.JoinDeclined {
		t.Fatalf("records = %+v", list)
	}
}

func TestTopicsFlow(t *testing.T) {
	h := newHarness(t, func(req llm.Request) string {
		u := req.Messages[0].Content
		switch {
		case strings.Contains(u, "怎么退款"):
			return `{"items":[{"i":0,"newTitle":"退款流程"},{"i":1,"noise":true},{"i":2,"newTitle":"退款 流程"},{"i":3,"topicId":999}]}`
		case strings.Contains(u, "私聊问充值"):
			return `{"items":[{"i":0,"newTitle":"充值方式"}]}`
		case strings.Contains(u, "模型总答不好"):
			return "抱歉，我无法处理这个请求。"
		}
		return `{"items":[]}`
	})
	ctx := context.Background()
	base := time.Now().Add(-time.Hour)
	h.groupMsg(t, "U1", "member", "请问怎么退款", "m1", base)
	h.groupMsg(t, "U2", "member", "哈哈哈哈", "m2", base.Add(time.Second))
	h.groupMsg(t, "A1", "admin", "退款找人工", "m3", base.Add(2*time.Second)) // 管理员的是答复，不算提问
	h.groupMsg(t, "U3", "member", "退款要多久到账", "m4", base.Add(3*time.Second))
	h.groupMsg(t, "U4", "member", "随便问问别的", "m5", base.Add(4*time.Second))
	h.groupMsg(t, "U5", "member", "好", "m6", base.Add(5*time.Second)) // 太短，不送模型
	conv, _ := h.st.UpsertConversation(ctx, store.ConvKey{Channel: "qqbot", ChatType: "private", ChatID: "P1", UserID: "P1"})
	pm := store.Message{ConversationID: conv.ID, Direction: store.DirIn, Content: "私聊问充值怎么弄"}
	_ = h.st.AddMessage(ctx, &pm)
	_, _ = h.st.Pool().Exec(ctx, `UPDATE messages SET created_at = $2 WHERE id = $1`, pm.ID, base) // 越过归类前的静置期
	h.o.cfg.Topics.WindowMax = 50

	n, err := h.o.ScanTopics(ctx)
	if err != nil || n != 3 {
		t.Fatalf("应归类 3 条（退款 ×2 近义并入 + 充值 ×1）：n=%d err=%v", n, err)
	}
	ranking, err := h.st.TopicRanking(ctx, base.Add(-time.Hour), 10)
	if err != nil || len(ranking) != 2 || ranking[0].Title != "退款流程" || ranking[0].Count != 2 || ranking[0].Users != 2 {
		t.Fatalf("排行 = %+v %v", ranking, err)
	}
	if len(ranking[0].Samples) != 2 || ranking[1].Title != "充值方式" {
		t.Fatalf("样例与私聊来源：%+v", ranking)
	}
	// 再扫：游标已推进，不重复计数
	if n, err := h.o.ScanTopics(ctx); err != nil || n != 0 {
		t.Fatalf("second scan n=%d err=%v", n, err)
	}
	if n := h.llm.count("问题归类助手"); n != 2 {
		t.Fatalf("归类调用 %d 次，want 2（群 + 私聊各一批）", n)
	}
	// 单群关闭问题排行：新消息不再归类
	off := false
	h.o.cfg.Groups.Policies = []settings.GroupPolicy{{Chat: "qqbot:G1", Topics: &off}}
	h.groupMsg(t, "U6", "member", "请问怎么退款呀", "m7", time.Now().Add(-5*time.Minute))
	if n, _ := h.o.ScanTopics(ctx); n != 0 {
		t.Fatalf("关闭的群不该归类，n=%d", n)
	}

	// 某一批模型一直答不出 JSON：前两轮报错、游标不动，第三轮跳过这一批，后面的消息照常归类
	bad := store.Message{ConversationID: conv.ID, Direction: store.DirIn, Content: "这条模型总答不好"}
	_ = h.st.AddMessage(ctx, &bad)
	_, _ = h.st.Pool().Exec(ctx, `UPDATE messages SET created_at = $2 WHERE id = $1`, bad.ID, time.Now().Add(-10*time.Minute))
	before := time.Now().Add(-20 * time.Minute).Truncate(time.Microsecond)
	_ = h.st.SetCursor(ctx, topicPrivateCursor, before)
	for i := 1; i < topicMaxFails; i++ {
		if _, err := h.o.ScanTopics(ctx); err == nil {
			t.Fatalf("第 %d 轮应报错", i)
		}
		if at, _, _ := h.st.Cursor(ctx, topicPrivateCursor); !at.Equal(before) {
			t.Fatalf("第 %d 轮游标不该动", i)
		}
	}
	if _, err := h.o.ScanTopics(ctx); err != nil {
		t.Fatalf("第 %d 轮应跳过这一批：%v", topicMaxFails, err)
	}
	if at, _, _ := h.st.Cursor(ctx, topicPrivateCursor); !at.After(before) {
		t.Fatal("跳过后游标应越过这一批")
	}
}

func TestTrimTies(t *testing.T) {
	t0 := time.Now()
	src := func(id int64, at time.Time) store.TopicSource { return store.TopicSource{ID: id, At: at} }
	got := trimTies([]store.TopicSource{src(1, t0), src(2, t0.Add(time.Second)), src(3, t0.Add(time.Second))})
	if len(got) != 1 || got[0].ID != 1 {
		t.Fatalf("末尾同一时刻的应留给下一批：%+v", got)
	}
	same := []store.TopicSource{src(1, t0), src(2, t0)}
	if got := trimTies(same); len(got) != 2 {
		t.Fatalf("整批同一时刻只能原样推进：%+v", got)
	}
}

// 带图消息：下载缩放后存库、随 user 消息交给模型；用量记下图片数与工具名。
func TestImageTurn(t *testing.T) {
	h := newHarness(t, func(req llm.Request) string {
		if req.HasImages() {
			return "看到了，是余额不足的报错。"
		}
		return "没看到图"
	})
	ctx := context.Background()
	img := channel.Image{ContentType: "image/png", Open: func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(pngBytes(t))), nil
	}}
	h.o.Handle(channel.Inbound{Channel: channel.QQBot, ChatType: channel.ChatPrivate, ChatID: "U1", SenderID: "U1",
		MessageID: "m1", Text: "这个报错什么意思", Mentioned: true, Images: []channel.Image{img}})
	waitFor(t, func() bool { return len(h.ad.texts()) > 0 })
	if sent := h.ad.texts(); !strings.Contains(sent[0], "余额不足") {
		t.Fatalf("模型应看到图片：%v", sent)
	}
	conv, _ := h.st.ConversationByKey(ctx, "qqbot", "U1", "U1")
	msgs, _ := h.st.ListMessages(ctx, conv.ID, 0, 10)
	if len(msgs) < 1 || msgs[0].Content != "这个报错什么意思 [图片]" || len(msgs[0].Images) != 1 {
		t.Fatalf("入站消息应带占位与图片：%+v", msgs)
	}
	if im, err := h.st.MessageImage(ctx, msgs[0].Images[0].ID); err != nil || im.MIME != "image/png" || len(im.Data) == 0 {
		t.Fatalf("图片字节：%v", err)
	}
	var images int
	var tools []string
	_ = h.st.Pool().QueryRow(ctx, `SELECT images, tool_names FROM llm_calls ORDER BY id DESC LIMIT 1`).Scan(&images, &tools)
	if images != 1 {
		t.Fatalf("用量应记 1 张图：%d %v", images, tools)
	}

	// 关闭识图：图片照样存，但不交给模型
	h.o.cfg.Agent.Vision = false
	h.o.Handle(channel.Inbound{Channel: channel.QQBot, ChatType: channel.ChatPrivate, ChatID: "U1", SenderID: "U1",
		MessageID: "m2", Text: "再看这个", Mentioned: true, Images: []channel.Image{img}})
	waitFor(t, func() bool { return len(h.ad.texts()) > 1 })
	if sent := h.ad.texts(); sent[1] != "没看到图" {
		t.Fatalf("关闭识图后不应带图：%v", sent)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("等待超时")
}

func TestJoinVerifyFlow(t *testing.T) {
	// TG 式入群审核：申请不带答案 → 私聊问 → 回复后模型按审核标准判定
	h := newHarness(t, func(req llm.Request) string {
		if strings.Contains(req.System, "入群审核员") {
			if strings.Contains(req.Messages[0].Content, "看文档") {
				return `{"approve": true, "reason": "说明了合理用途"}`
			}
			return `{"approve": false, "reason": "与本群无关"}`
		}
		return "{}"
	})
	ctx := context.Background()
	h.ad.name = channel.Telegram
	h.o.reg.Replace(ctx, []channel.Adapter{h.ad}, nil)
	cfg := h.cfg
	cfg.JoinReview = settings.JoinReview{Enabled: true, Criteria: "使用本产品的开发者可以通过", Question: "你申请入群的原因？", TimeoutMin: 30, TimeoutAction: "decline", RejectReason: "不符合入群条件"}
	h.o.cfg = cfg

	req := channel.Inbound{Kind: channel.KindJoinRequest, Channel: channel.Telegram, ChatType: channel.ChatGroup, ChatID: "-100", ChatTitle: "用户群",
		SenderID: "7", SenderName: "小七", JoinRequest: &channel.JoinRequest{Answer: "developer", NeedsAnswer: true}}
	h.o.reviewJoin(cfg, req)
	list, _, _ := h.st.ListJoinRequests(ctx, 1, 20)
	if len(list) != 1 || list[0].Decision != store.JoinAwaiting || list[0].Answer != "developer" {
		t.Fatalf("awaiting record = %+v", list)
	}
	if texts := h.ad.texts(); len(texts) != 1 || texts[0] != "你申请入群的原因？" || h.ad.sent[0].ChatType != channel.ChatPrivate || h.ad.sent[0].ChatID != "7" {
		t.Fatalf("question dm = %+v", h.ad.sent)
	}
	// 无关的人私聊不受影响；申请人发空消息被要求用文字回复；申请人回答后判定通过
	if h.o.answerJoin(ctx, cfg, channel.Inbound{Channel: channel.Telegram, ChatType: channel.ChatPrivate, ChatID: "8", SenderID: "8", Text: "hi"}) {
		t.Fatal("stranger's dm must not be treated as join answer")
	}
	h.o.Handle(channel.Inbound{Channel: channel.Telegram, ChatType: channel.ChatPrivate, ChatID: "7", SenderID: "7", Images: make([]channel.Image, 1)})
	if texts := h.ad.texts(); len(texts) != 2 || texts[1] != joinNeedTextAnswer {
		t.Fatalf("empty answer reply = %v", texts)
	}
	h.o.Handle(channel.Inbound{Channel: channel.Telegram, ChatType: channel.ChatPrivate, ChatID: "7", SenderID: "7", Text: "想看文档问问题", Mentioned: false})
	waitUntil(t, "审批完成", func() bool { h.ad.mu.Lock(); defer h.ad.mu.Unlock(); return len(h.ad.reviews) == 1 })
	if !h.ad.reviews[0] {
		t.Fatal("should approve")
	}
	waitUntil(t, "记录回写", func() bool {
		list, _, _ = h.st.ListJoinRequests(ctx, 1, 20)
		return len(list) == 1 && list[0].Decision == store.JoinApproved
	})
	if list[0].Answer != "想看文档问问题" || !strings.HasPrefix(list[0].Detail, "模型判定：") {
		t.Fatalf("approved record = %+v", list[0])
	}
	waitUntil(t, "结果私聊", func() bool { return len(h.ad.texts()) == 3 })
	if texts := h.ad.texts(); texts[2] != "验证通过，已同意你加入「用户群」。" {
		t.Fatalf("approved dm = %v", texts)
	}
	if _, ok, _ := h.st.PeekJoinPending(ctx, channel.Telegram, "7"); ok {
		t.Fatal("pending must be consumed")
	}
	// 没有待回答申请时，这条私聊应当进入正常问答（这里渠道关了响应私聊 → 直接丢弃，不报错）
	h.o.Handle(channel.Inbound{Channel: channel.Telegram, ChatType: channel.ChatPrivate, ChatID: "7", SenderID: "7", Text: "再发一条"})

	// 超时：自动拒绝并私聊告知
	req.SenderID, req.SenderName = "9", "小九"
	h.o.reviewJoin(cfg, req)
	w, ok, _ := h.st.PeekJoinPending(ctx, channel.Telegram, "9")
	if !ok {
		t.Fatal("pending expected")
	}
	h.o.expireJoin(ctx, cfg, w)
	list, _, _ = h.st.ListJoinRequests(ctx, 1, 20)
	if len(list) != 2 || list[0].UserID != "9" || list[0].Decision != store.JoinDeclined || list[0].Detail != "超时未回复，自动拒绝" {
		t.Fatalf("expired record = %+v", list[0])
	}
	if len(h.ad.reviews) != 2 || h.ad.reviews[1] {
		t.Fatalf("reviews = %v", h.ad.reviews)
	}
	if texts := h.ad.texts(); texts[len(texts)-1] != joinExpiredDeclineText {
		t.Fatalf("expired dm = %v", texts)
	}
	// 回复与超时只有一方处理：待回答记录已摘掉，再超时一次是空操作
	h.o.expireJoin(ctx, cfg, w)
	if len(h.ad.reviews) != 2 {
		t.Fatal("expire twice must not review twice")
	}
	// 模型调用记了用途
	if n := h.llm.count("入群审核员"); n != 1 {
		t.Fatalf("judge calls = %d", n)
	}
}

func TestModerationFlow(t *testing.T) {
	h := newHarness(t, func(req llm.Request) string {
		if strings.Contains(req.System, "广告识别员") {
			switch {
			case strings.Contains(req.Messages[0].Content, "加我微信"):
				return `{"spam": true, "confidence": 0.95, "reason": "引流加微信"}`
			case strings.Contains(req.Messages[0].Content, "可能是广告"):
				return `{"spam": true, "confidence": 0.5, "reason": "拿不准"}`
			}
			return `{"spam": false, "confidence": 0.9, "reason": "正常提问"}`
		}
		return "{}"
	})
	ctx := context.Background()
	h.ad.name = channel.Telegram
	h.o.reg.Replace(ctx, []channel.Adapter{h.ad}, nil)
	cfg := h.cfg
	cfg.Moderation.Enabled = true
	cfg.Moderation.BanAfter = 2
	h.o.cfg = cfg

	// 新成员入群后发链接：规则层同步命中，不进时间线，后台删消息 + 禁言
	h.o.Handle(channel.Inbound{Kind: channel.KindMemberJoin, Channel: channel.Telegram, ChatType: channel.ChatGroup, ChatID: "-100", SenderID: "7", SenderName: "小七"})
	msg := channel.Inbound{Channel: channel.Telegram, ChatType: channel.ChatGroup, ChatID: "-100", ChatTitle: "用户群", MessageID: "m1",
		SenderID: "7", SenderName: "小七", SenderRole: channel.RoleMember, Text: "低价代充 https://spam.io", Links: []string{"https://spam.io"}}
	h.o.Handle(msg)
	waitUntil(t, "规则处置", func() bool { return len(h.ad.acts()) == 2 })
	if acts := h.ad.acts(); acts[0] != "delete:m1" || acts[1] != "mute:7" {
		t.Fatalf("acts = %v", acts)
	}
	if chats, _ := h.st.GroupChats(ctx); len(chats) != 0 {
		t.Fatal("spam must not enter the timeline")
	}
	var list []store.ModerationAction
	waitUntil(t, "处置记录", func() bool {
		list, _, _ = h.st.ListModerationActions(ctx, 1, 20)
		return len(list) == 1 && list[0].Action == store.ModActionMute
	})
	if list[0].Source != store.ModSourceRule || list[0].Reason != "新成员发送链接" || list[0].Detail != "" || list[0].Content != "低价代充 https://spam.io" {
		t.Fatalf("record = %+v", list[0])
	}
	// 管理员发同样的内容：豁免
	h.o.Handle(channel.Inbound{Channel: channel.Telegram, ChatType: channel.ChatGroup, ChatID: "-100", MessageID: "m2", SenderID: "A1", SenderRole: channel.RoleAdmin, Text: "https://spam.io", Links: []string{"https://spam.io"}})
	if chats, _ := h.st.GroupChats(ctx); len(chats) != 1 {
		t.Fatal("admin message must be buffered")
	}
	// 第二次命中：7 天内累计 2 次 → 升级封禁
	msg.MessageID = "m3"
	h.o.Handle(msg)
	waitUntil(t, "升级封禁", func() bool { acts := h.ad.acts(); return len(acts) == 4 && acts[3] == "ban:7" })
	list, _, _ = h.st.ListModerationActions(ctx, 1, 20)
	if list[0].Action != store.ModActionBan || !strings.Contains(list[0].Reason, "升级封禁") {
		t.Fatalf("escalated = %+v", list[0])
	}

	// 老成员带联系方式：规则层放行、进时间线，模型层判定为广告后删消息并从时间线移除
	old := channel.Inbound{Channel: channel.Telegram, ChatType: channel.ChatGroup, ChatID: "-100", MessageID: "m4", SenderID: "8", SenderName: "老八", SenderRole: channel.RoleMember, Text: "想要的加我微信 abc123"}
	h.o.Handle(old)
	waitUntil(t, "模型处置", func() bool { return len(h.ad.acts()) == 6 })
	if acts := h.ad.acts(); acts[4] != "delete:m4" || acts[5] != "mute:8" {
		t.Fatalf("llm acts = %v", acts)
	}
	waitUntil(t, "时间线清理", func() bool {
		rows, _ := h.st.Pool().Query(ctx, `SELECT platform_msg_id FROM group_messages WHERE chat_id = '-100'`)
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			ids = append(ids, id)
		}
		return len(ids) == 1 && ids[0] == "m2"
	})
	// 置信度不足：只记录
	h.o.Handle(channel.Inbound{Channel: channel.Telegram, ChatType: channel.ChatGroup, ChatID: "-100", MessageID: "m5", SenderID: "8", SenderRole: channel.RoleMember, Text: "可能是广告 @someone", MentionsUser: true})
	waitUntil(t, "仅记录", func() bool {
		list, _, _ = h.st.ListModerationActions(ctx, 1, 20)
		return len(list) == 4 && list[0].Action == store.ModActionNone
	})
	if list[0].Detail != "置信度不足，仅记录" || len(h.ad.acts()) != 6 {
		t.Fatalf("low confidence = %+v acts=%v", list[0], h.ad.acts())
	}
	// 普通提问不送模型（没有可疑特征）
	before := h.llm.count("广告识别员")
	h.o.Handle(channel.Inbound{Channel: channel.Telegram, ChatType: channel.ChatGroup, ChatID: "-100", MessageID: "m6", SenderID: "8", SenderRole: channel.RoleMember, Text: "请问怎么充值"})
	time.Sleep(100 * time.Millisecond)
	if h.llm.count("广告识别员") != before {
		t.Fatal("plain question must not call the model")
	}

	// 误判恢复：解除限制并标记；再恢复一次报错
	muted := list[3] // 最早一条（规则禁言）
	if err := h.o.RevertModeration(ctx, muted.ID); err != nil {
		t.Fatal(err)
	}
	if acts := h.ad.acts(); acts[len(acts)-1] != "unrestrict:7" {
		t.Fatalf("revert acts = %v", acts)
	}
	if err := h.o.RevertModeration(ctx, muted.ID); err != ErrModerationReverted {
		t.Fatalf("second revert = %v", err)
	}
	// 关闭治理后不再处置
	cfg.Moderation.Enabled = false
	h.o.cfg = cfg
	msg.MessageID = "m7"
	h.o.Handle(msg)
	time.Sleep(100 * time.Millisecond)
	if len(h.ad.acts()) != 7 {
		t.Fatalf("disabled moderation acted: %v", h.ad.acts())
	}
}

func groupInbound(id, user, text string, mentioned bool) channel.Inbound {
	return channel.Inbound{Channel: channel.QQBot, ChatType: channel.ChatGroup, ChatID: "G1",
		SenderID: user, SenderName: user, MessageID: id, Text: text, Mentioned: mentioned}
}

func (h *harness) waitWorker(t *testing.T) {
	t.Helper()
	waitUntil(t, "会话队列清空", func() bool {
		h.o.mu.Lock()
		defer h.o.mu.Unlock()
		return len(h.o.workers) == 0
	})
}

func TestGroupAnnouncementContext(t *testing.T) {
	h := newHarness(t, func(llm.Request) string { return "正常点名的答案" })
	h.o.cfg.Agent.AckEnabled = true
	in := groupInbound("notice", "A", "今晚维护", false)
	in.SenderRole = channel.RoleAdmin
	h.o.Handle(in)
	h.waitWorker(t)
	if len(h.llm.reqs) != 0 || len(h.ad.texts()) != 0 {
		t.Fatalf("未点名的公告触发了回答或回执：%v", h.ad.texts())
	}

	in.MessageID, in.Text, in.Mentioned = "normal", "请问怎么使用", true
	h.o.Handle(in)
	h.waitWorker(t)
	if len(h.llm.reqs) != 1 || len(h.ad.texts()) != 2 ||
		!strings.Contains(groupJSON(lastUser(h.llm.reqs[0]).Content), "今晚维护") {
		t.Fatalf("管理员普通点名应触发，且背景应包含公告：%v", h.ad.texts())
	}
}
