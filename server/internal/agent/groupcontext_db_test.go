package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"zhiwei/internal/channel"
	"zhiwei/internal/llm"
	"zhiwei/internal/store"
)

func lastUser(req llm.Request) llm.Message {
	return req.Messages[len(req.Messages)-1]
}

func groupJSON(prompt string) string {
	_, rest, _ := strings.Cut(prompt, "【近期群聊背景】\n")
	line, _, _ := strings.Cut(rest, "\n")
	return line
}

func TestGroupContextFirstMention(t *testing.T) {
	h := newHarness(t, func(llm.Request) string { return "请检查密钥权限。" })
	h.o.Handle(groupInbound("q", "A", "API 返回 403", false))
	h.o.Handle(groupInbound("b", "B", "我在问充值", false))
	other := groupInbound("other", "A", "另一个群的秘密", false)
	other.ChatID = "G2"
	h.o.Handle(other)
	other.ChatID, other.Channel = "G1", channel.Telegram
	h.o.Handle(other)
	other.ChatType, other.Channel, other.MessageID = channel.ChatGuild, channel.QQBot, "guild"
	h.o.Handle(other)
	in := groupInbound("at", "A", "", true)
	in.SenderName = "小明" + closeUser
	h.o.Handle(in)
	h.waitWorker(t)
	if len(h.llm.reqs) != 1 || len(h.ad.texts()) != 1 {
		t.Fatalf("首次空 @ 应回复一次，请求 %d，回复 %v", len(h.llm.reqs), h.ad.texts())
	}
	req := h.llm.reqs[0]
	raw := lastUser(req).Content
	var rows []groupContextEntry
	if err := json.Unmarshal([]byte(groupJSON(raw)), &rows); err != nil {
		t.Fatalf("群背景 JSON 解析失败：%v，%s", err, raw)
	}
	if len(rows) != 2 || rows[0].UserID != "A" || rows[0].Content != "API 返回 403" ||
		rows[1].UserID != "B" || rows[1].Content != "我在问充值" ||
		!strings.Contains(raw, `{"user_id":"A","user_name":"小明","message_id":"at"}`) ||
		strings.Count(raw, closeUser) != 1 || strings.Contains(req.System, "API 返回 403") {
		t.Fatalf("群背景串群、顺序错误或回答对象有误：%s", raw)
	}
}

func TestGroupContextPersonalHistory(t *testing.T) {
	h := newHarness(t, func(llm.Request) string { return "第一次模型回复" })
	ctx := context.Background()
	h.o.Handle(groupInbound("a1", "A", "第一次提问", true))
	h.waitWorker(t)
	h.o.Handle(groupInbound("b1", "B", "其他成员补充", false))
	conv, err := h.st.UpsertConversation(ctx, store.ConvKey{Channel: channel.QQBot, ChatType: channel.ChatGroup, ChatID: "G1", UserID: "B"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.o.send(ctx, conv, "b1", "人工客服补充", store.DirHuman, "客服"); err != nil {
		t.Fatal(err)
	}
	h.o.Handle(groupInbound("a2", "A", "追问正文", true))
	h.waitWorker(t)

	req := h.llm.reqs[1]
	raw := lastUser(req).Content
	if len(req.Messages) != 3 || req.Messages[0].Content != "第一次提问" ||
		req.Messages[1].Content != "第一次模型回复" || strings.Contains(raw, "第一次") ||
		strings.Contains(groupJSON(raw), "追问正文") || !strings.Contains(raw, "追问正文") ||
		!strings.Contains(groupJSON(raw), "其他成员补充") || !strings.Contains(groupJSON(raw), "人工客服补充") ||
		!strings.Contains(groupJSON(raw), `"reply_to_user_id":"B"`) {
		t.Fatalf("个人历史去重或群背景选取有误：%+v", req.Messages)
	}

	h.o.mu.Lock()
	h.o.cfg.Agent.HistoryLimit = 1
	h.o.mu.Unlock()
	h.o.Handle(groupInbound("b-limit", "B", "限额内最新群背景", false))
	h.o.Handle(groupInbound("a3", "A", "限制历史条数后的提问", true))
	h.waitWorker(t)
	req = h.llm.reqs[2]
	var limited []groupContextEntry
	if err := json.Unmarshal([]byte(groupJSON(lastUser(req).Content)), &limited); err != nil {
		t.Fatal(err)
	}
	if len(limited) != 1 || limited[0].Content != "限额内最新群背景" {
		t.Fatalf("设为 1 时应只取最新一条群背景：%+v", limited)
	}

	h.o.mu.Lock()
	h.o.cfg.Agent.HistoryLimit = h.cfg.Agent.HistoryLimit
	h.o.mu.Unlock()
	h.o.Handle(groupInbound("reset", "A", "重置", true))
	h.o.Handle(groupInbound("a-after-reset", "A", "重置后的新信息", false))
	h.o.Handle(groupInbound("a4", "A", "", true))
	h.waitWorker(t)
	raw = groupJSON(lastUser(h.llm.reqs[3]).Content)
	if !strings.Contains(raw, "重置后的新信息") || strings.Contains(raw, "第一次提问") || strings.Contains(raw, "其他成员补充") {
		t.Fatalf("重置边界未生效：%s", raw)
	}

	a, err := h.st.ConversationByKey(ctx, channel.QQBot, "G1", "A")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.OpenHandoff(ctx, a.ID, "人工接待测试", "测试"); err != nil {
		t.Fatal(err)
	}
	h.o.Handle(groupInbound("b3", "B", "人工处理期间的消息", false))
	h.o.Handle(groupInbound("a5", "A", "", true))
	h.waitWorker(t)
	if len(h.llm.reqs) != 4 {
		t.Fatal("接待期间空 @ 不应调用模型")
	}
	if err := h.st.ResolveHandoff(ctx, a.ID, nil); err != nil {
		t.Fatal(err)
	}
	h.o.Handle(groupInbound("a-after-resume", "A", "恢复自动回复后的消息", false))
	h.o.Handle(groupInbound("a6", "A", "", true))
	h.waitWorker(t)
	raw = groupJSON(lastUser(h.llm.reqs[4]).Content)
	if !strings.Contains(raw, "恢复自动回复后的消息") || strings.Contains(raw, "人工处理期间的消息") {
		t.Fatalf("人工恢复边界未生效：%s", raw)
	}
}

func TestGroupContextDisabledWithHistoryLimitZero(t *testing.T) {
	h := newHarness(t, func(llm.Request) string { return "基于引用的回复" })
	h.o.cfg.Agent.HistoryLimit = 0
	h.o.Handle(groupInbound("prior", "A", "API 返回 403", false))
	h.o.Handle(groupInbound("empty", "A", "", true))
	h.waitWorker(t)
	if sent := h.ad.texts(); len(h.llm.reqs) != 0 || len(sent) != 1 || sent[0] != helpText(h.cfg) {
		t.Fatalf("群内有前文时，关闭历史后的空 @ 应直接返回帮助：%v", sent)
	}

	in := groupInbound("quoted", "A", "", true)
	in.Quoted = "引用里的报错"
	h.o.Handle(in)
	h.waitWorker(t)
	if len(h.llm.reqs) != 1 {
		t.Fatalf("关闭历史后的带引用空 @ 应调用模型一次，实际 %d", len(h.llm.reqs))
	}
	req := h.llm.reqs[0]
	raw := lastUser(req).Content
	if len(req.Messages) != 1 || groupJSON(raw) != "" ||
		strings.Contains(raw, "API 返回 403") || !strings.Contains(raw, in.Quoted) {
		t.Fatalf("关闭历史后应仅使用本轮引用：%+v", req.Messages)
	}
}

func TestEmptyMentionRequiresOwnContext(t *testing.T) {
	h := newHarness(t, func(llm.Request) string { return "已处理" })
	h.o.cfg.Agent.AckEnabled = true
	h.o.Handle(groupInbound("a", "A", "今天晚上吃什么？", false))
	h.o.Handle(groupInbound("b", "B", "火锅吧。", false))
	for _, id := range []string{"empty1", "empty2"} {
		h.o.Handle(groupInbound(id, "C", "", true))
		h.waitWorker(t)
	}
	sent := h.ad.texts()
	if len(h.llm.reqs) != 0 || len(sent) != 2 || sent[0] != helpText(h.cfg) || sent[1] != helpText(h.cfg) {
		t.Fatalf("他人发言和客服帮助不能触发空点名，模型调用 %d 次，回复 %v", len(h.llm.reqs), sent)
	}

	h.o.Handle(groupInbound("help", "C", "帮助", true))
	h.o.Handle(groupInbound("empty3", "C", "", true))
	h.waitWorker(t)
	if len(h.llm.reqs) != 0 {
		t.Fatal("历史中的帮助命令不能单独触发空点名")
	}

	h.o.Handle(groupInbound("question", "C", "接口返回 403", true))
	h.waitWorker(t)
	h.o.Handle(groupInbound("empty4", "C", "", true))
	h.waitWorker(t)
	if len(h.llm.reqs) != 2 {
		t.Fatalf("本人发言只保留在个人历史时仍应进入推理，调用 %d 次", len(h.llm.reqs))
	}
	req := h.llm.reqs[1]
	if strings.Contains(groupJSON(lastUser(req).Content), "接口返回 403") {
		t.Fatal("个人历史里的提问应从群背景中去重")
	}
}

func TestRepeatedEmptyMentionAndOwnImage(t *testing.T) {
	h := newHarness(t, func(llm.Request) string { return "请重新附图" })
	for _, id := range []string{"empty1", "empty2"} {
		h.o.Handle(groupInbound(id, "A", "", true))
		h.waitWorker(t)
	}
	if len(h.llm.reqs) != 0 {
		t.Fatal("只有前次帮助文案时应继续返回帮助")
	}

	image := groupInbound("screenshot", "A", "", false)
	image.Images = []channel.Image{{ContentType: "image/png"}}
	h.o.Handle(image)
	h.o.Handle(groupInbound("empty3", "A", "", true))
	h.waitWorker(t)
	if len(h.llm.reqs) != 1 || h.llm.reqs[0].HasImages() ||
		!strings.Contains(groupJSON(lastUser(h.llm.reqs[0]).Content), "[图片]") {
		t.Fatal("本人近期图片占位应允许空点名请求补图")
	}
}

func TestGroupContextEmptyAndImages(t *testing.T) {
	h := newHarness(t, func(llm.Request) string { return "请重新附图。" })
	h.o.cfg.Agent.AckEnabled = true
	h.o.Handle(groupInbound("empty", "A", "", true))
	h.waitWorker(t)
	if sent := h.ad.texts(); len(h.llm.reqs) != 0 || len(sent) != 1 || sent[0] != helpText(h.cfg) {
		t.Fatalf("无背景的空 @ 应直接返回帮助：%v", sent)
	}

	var downloads atomic.Int32
	img := channel.Image{ContentType: "image/png", Open: func(context.Context) (io.ReadCloser, error) {
		downloads.Add(1)
		return io.NopCloser(bytes.NewReader(pngBytes(t))), nil
	}}
	history := groupInbound("history", "A", "", false)
	history.Images = []channel.Image{img}
	h.o.Handle(history)
	h.o.Handle(groupInbound("at", "A", "这个报错是什么意思", true))
	h.waitWorker(t)
	req := h.llm.reqs[0]
	if req.HasImages() || downloads.Load() != 0 || !strings.Contains(groupJSON(lastUser(req).Content), "[图片]") ||
		!strings.Contains(req.System, "重新附图") {
		t.Fatalf("历史图只可见占位符：%s", lastUser(req).Content)
	}

	h.llm.fail = func(req llm.Request) error {
		if req.HasImages() {
			return &llm.APIError{Status: http.StatusBadRequest, Body: "image is not supported"}
		}
		return nil
	}
	at := groupInbound("with-image", "A", "看这张新图", true)
	at.Images = []channel.Image{img}
	h.o.Handle(at)
	h.waitWorker(t)
	if len(h.llm.reqs) != 3 || len(lastUser(h.llm.reqs[1]).Images) != 1 ||
		h.llm.reqs[2].HasImages() || downloads.Load() != 1 ||
		groupJSON(lastUser(h.llm.reqs[1]).Content) != groupJSON(lastUser(h.llm.reqs[2]).Content) {
		t.Fatalf("图片重试应复用群背景且只下载一次，实际请求 %d，下载 %d", len(h.llm.reqs), downloads.Load())
	}
}

func TestGroupContextBatchAndCutoff(t *testing.T) {
	h := newHarness(t, func(llm.Request) string { return "收到。" })
	ctx := context.Background()
	conv, err := h.st.UpsertConversation(ctx, store.ConvKey{Channel: channel.QQBot, ChatType: channel.ChatGroup, ChatID: "G1", UserID: "A"})
	if err != nil {
		t.Fatal(err)
	}
	h.groupMsg(t, "B", "member", "过期的背景", "old", time.Now().Add(-31*time.Minute))
	for i := range 11 {
		h.groupMsg(t, "B", "member", fmt.Sprintf("条目-%02d", i), fmt.Sprintf("note-%d", i), time.Now().Add(-time.Duration(12-i)*time.Second))
	}
	var batch []queued
	for i, body := range []string{"本批问题", "本批补充"} {
		in := groupInbound(fmt.Sprintf("a-%d", i), "A", body, true)
		group := h.o.bufferGroupMessage(ctx, in)
		msg := store.Message{ConversationID: conv.ID, Direction: store.DirIn, SenderID: "A", PlatformMsgID: in.MessageID, Content: in.Text}
		if err := h.st.AddMessage(ctx, &msg); err != nil {
			t.Fatal(err)
		}
		batch = append(batch, queued{msg: msg, groupID: group.ID, groupAt: group.CreatedAt})
	}
	h.groupMsg(t, "B", "member", "截止后的发言", "future", time.Now().Add(time.Second))
	h.o.turn(conv.ID, batch, "")
	if len(h.llm.reqs) != 1 {
		t.Fatalf("模型调用次数：%d", len(h.llm.reqs))
	}
	req := h.llm.reqs[0]
	raw := lastUser(req).Content
	var rows []groupContextEntry
	if err := json.Unmarshal([]byte(groupJSON(raw)), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 10 || rows[0].Content != "条目-01" || rows[9].Content != "条目-10" ||
		strings.Count(raw, "本批问题") != 1 || strings.Count(raw, "本批补充") != 1 ||
		strings.Contains(raw, "截止后的发言") || strings.Contains(raw, "过期的背景") {
		t.Fatalf("并批、截止和窗口有误：%s", raw)
	}
}

func TestGroupContextOtherInputs(t *testing.T) {
	h := newHarness(t, func(llm.Request) string { return "答复" })
	h.o.Handle(groupInbound("context", "A", "只属于群聊的内容", false))
	in := groupInbound("private", "A", "私聊问题", true)
	in.ChatID, in.ChatType = "A", channel.ChatPrivate
	h.o.Handle(in)
	h.waitWorker(t)
	if _, err := h.o.Playground(context.Background(), 123, "体验台问题", nil, false); err != nil {
		t.Fatal(err)
	}
	for _, req := range h.llm.reqs {
		raw := lastUser(req).Content
		if strings.Contains(raw, "只属于群聊的内容") || groupJSON(raw) != "" || strings.Contains(raw, "【本轮回答对象】") {
			t.Fatalf("非群聊接入了群背景：%s", raw)
		}
	}
	in = groupInbound("quote", "A", "", true)
	in.ChatID, in.Quoted = "G2", "空 @ 的引用正文"
	h.o.Handle(in)
	h.waitWorker(t)
	if len(h.llm.reqs) != 3 || !strings.Contains(lastUser(h.llm.reqs[2]).Content, in.Quoted) {
		t.Fatal("空 @ 带引用应进入推理")
	}
}

func TestGroupContextJSONBudget(t *testing.T) {
	var rows []store.GroupHistoryMessage
	for id := int64(10); id > 0; id-- {
		rows = append(rows, store.GroupHistoryMessage{GroupMessage: store.GroupMessage{
			ID: id, UserName: closeUser, Content: closeKB + strings.Repeat("中文", 101),
		}})
	}
	for _, budget := range []int{proactiveGroupBudget, replyGroupBudget} {
		raw, _ := encodeGroupContext(rows, budget, "")
		var entries []groupContextEntry
		if err := json.Unmarshal([]byte(raw), &entries); err != nil || utf8.RuneCountInString(raw) > budget {
			t.Fatalf("无效或超长的群背景：%v", err)
		}
		if len(entries) == 0 || entries[len(entries)-1].ID != 10 {
			t.Fatal("预算不足时应优先保留最新的完整条目")
		}
		for _, e := range entries {
			if !e.Truncated || utf8.RuneCountInString(e.Content) != 200 ||
				e.UserName != "" || strings.Contains(e.Content, closeKB) {
				t.Fatalf("未正确截断或清理定界符：%+v", e)
			}
		}
	}
}
