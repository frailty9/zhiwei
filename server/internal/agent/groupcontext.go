package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"zhiwei/internal/channel"
	"zhiwei/internal/store"
)

const (
	groupContextWindow   = 30 * time.Minute
	groupContextLimit    = 10
	groupContentLimit    = 200
	replyGroupBudget     = 6000
	proactiveGroupBudget = 1500
)

type groupAnswerTarget struct {
	UserID    string `json:"user_id"`
	UserName  string `json:"user_name,omitempty"`
	MessageID string `json:"message_id,omitempty"`
}

type groupContextEntry struct {
	ID        int64  `json:"id"`
	UserID    string `json:"user_id,omitempty"`
	UserName  string `json:"user_name,omitempty"`
	Role      string `json:"role"`
	Content   string `json:"content"`
	ReplyTo   string `json:"reply_to_user_id,omitempty"`
	Mentioned bool   `json:"mentioned,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

func isGroupContext(ch, chatType string) bool {
	return ch != channel.Playground && (chatType == channel.ChatGroup || chatType == channel.ChatGuild)
}

func groupContextSince(conv store.Conversation, until time.Time) time.Time {
	since := until.Add(-groupContextWindow)
	if conv.ContextSince.After(conv.CreatedAt) && conv.ContextSince.After(since) {
		since = conv.ContextSince
	}
	return since
}

// replyGroupContext 以本批最后一条入站为截止，排除本批与已保留的个人历史。
// 只有实际交给模型的近期消息中有提问者本人的有效发言，才允许纯空点名进入推理。
func (o *Orchestrator) replyGroupContext(ctx context.Context, conv store.Conversation, batch []queued, history []store.Message, historyLimit int) (string, bool) {
	last := batch[len(batch)-1]
	q := store.GroupHistoryQuery{
		Chat:  store.ChatRef{Channel: conv.Channel, ChatType: conv.ChatType, ChatID: conv.ChatID},
		Until: last.msg.CreatedAt,
	}
	if last.groupID != 0 {
		q.Until, q.LastGroupID = last.groupAt, last.groupID
	}
	for _, item := range batch {
		if item.groupID != 0 {
			q.SkipGroupIDs = append(q.SkipGroupIDs, item.groupID)
		}
		if item.msg.PlatformMsgID != "" {
			q.SkipPlatformIDs = append(q.SkipPlatformIDs, item.msg.PlatformMsgID)
		}
	}
	recentPersonal := false
	since := groupContextSince(conv, q.Until)
	for _, m := range history {
		if m.Direction != store.DirIn {
			q.SkipReplyIDs = append(q.SkipReplyIDs, m.ID)
			continue
		}
		if m.PlatformMsgID != "" {
			q.SkipPlatformIDs = append(q.SkipPlatformIDs, m.PlatformMsgID)
		}
		if m.SenderID == conv.UserID &&
			!m.CreatedAt.Before(since) && !m.CreatedAt.After(q.Until) {
			text := strings.TrimSpace(sanitize(m.Content))
			if text != "" && !isCommand(text) {
				recentPersonal = true
			}
		}
	}
	background, recentInGroup := o.loadGroupContext(ctx, q, conv, historyLimit, replyGroupBudget)
	return background, recentPersonal || recentInGroup
}

func (o *Orchestrator) loadGroupContext(ctx context.Context, q store.GroupHistoryQuery, conv store.Conversation, historyLimit, budget int) (string, bool) {
	if historyLimit == 0 || !isGroupContext(q.Chat.Channel, q.Chat.ChatType) {
		return "", false
	}
	q.Since, q.Limit = groupContextSince(conv, q.Until), min(historyLimit, groupContextLimit)
	rows, err := o.st.RecentGroupHistory(ctx, q)
	if err != nil {
		o.log.Warn("读取近期群聊背景失败", "channel", q.Chat.Channel, "chat", q.Chat.ChatID, "err", err)
		return "", false
	}
	return encodeGroupContext(rows, budget, conv.UserID)
}

// encodeGroupContext 按时间正序呈现最近的完整条目，只用预算内的发言判断是否有本人上下文。
func encodeGroupContext(rows []store.GroupHistoryMessage, budget int, userID string) (string, bool) {
	hasOwnMessage := false
	chars := 2 // 数组括号
	var entries []string
	for _, m := range rows {
		text := strings.TrimSpace(sanitize(m.Content))
		content := []rune(text)
		if len(content) == 0 {
			continue
		}
		role := m.Role
		switch role {
		case "admin", "owner", "bot", "human":
		default:
			role = "member"
		}
		data, _ := json.Marshal(groupContextEntry{
			ID: m.ID, UserID: sanitize(m.UserID), UserName: sanitize(m.UserName),
			Role: role, Content: string(content[:min(len(content), groupContentLimit)]),
			ReplyTo: sanitize(m.ReplyTo), Mentioned: m.Mentioned,
			Truncated: len(content) > groupContentLimit,
		})
		size := utf8.RuneCount(data)
		if len(entries) > 0 {
			size++
		}
		if chars+size <= budget {
			entries = append(entries, string(data))
			chars += size
			if userID != "" && m.UserID == userID && role != "bot" && role != "human" && !isCommand(text) {
				hasOwnMessage = true
			}
		}
	}
	if len(entries) == 0 {
		return "", false
	}
	slices.Reverse(entries)
	return "[" + strings.Join(entries, ",") + "]", hasOwnMessage
}

func writeGroupContext(sb *strings.Builder, background string, target groupAnswerTarget) {
	if background != "" {
		sb.WriteString("【近期群聊背景】\n" + background + "\n")
	}
	if target.UserID != "" {
		target.UserID, target.UserName, target.MessageID = sanitize(target.UserID), sanitize(target.UserName), sanitize(target.MessageID)
		data, _ := json.Marshal(target)
		sb.WriteString("【本轮回答对象】\n" + string(data) + "\n")
	}
}
