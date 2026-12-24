package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// GroupMessage 群消息时间线的一行（见迁移 20261023162000）。
type GroupMessage struct {
	ID            int64     `json:"id"`
	Channel       string    `json:"channel"`
	ChatType      string    `json:"chatType"`
	ChatID        string    `json:"chatId"`
	UserID        string    `json:"userId"`
	UserName      string    `json:"userName"`
	Role          string    `json:"role"`
	Content       string    `json:"content"`
	PlatformMsgID string    `json:"-"`
	Mentioned     bool      `json:"mentioned"`
	CreatedAt     time.Time `json:"createdAt"`
}

// IsStaff 群主 / 管理员的发言视为客服答复。
func (m GroupMessage) IsStaff() bool {
	return m.Role == "owner" || m.Role == "admin"
}

type ChatRef struct {
	Channel  string `json:"channel"`
	ChatType string `json:"chatType"`
	ChatID   string `json:"chatId"`
}

// Key channel:chatId，与群白名单、游标的写法一致。
func (c ChatRef) Key() string { return c.Channel + ":" + c.ChatID }

const groupMsgCols = `id, channel, chat_type, chat_id, user_id, user_name, role, content, platform_msg_id, mentioned, created_at`

func scanGroupMessages(rows pgx.Rows) ([]GroupMessage, error) {
	defer rows.Close()
	list := []GroupMessage{}
	for rows.Next() {
		var m GroupMessage
		if err := rows.Scan(&m.ID, &m.Channel, &m.ChatType, &m.ChatID, &m.UserID, &m.UserName, &m.Role, &m.Content,
			&m.PlatformMsgID, &m.Mentioned, &m.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	return list, rows.Err()
}

// AddGroupMessage 写入群时间线并返回记录位置，重复投递时合并点名状态。
func (s *Store) AddGroupMessage(ctx context.Context, m *GroupMessage) error {
	if m.ChatType == "" {
		m.ChatType = "group"
	}
	return s.pool.QueryRow(ctx, `INSERT INTO group_messages
		(channel, chat_type, chat_id, user_id, user_name, role, content, platform_msg_id, mentioned)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (channel, chat_id, platform_msg_id) WHERE platform_msg_id <> ''
		DO UPDATE SET mentioned = group_messages.mentioned OR EXCLUDED.mentioned
		RETURNING id, created_at`,
		m.Channel, m.ChatType, m.ChatID, m.UserID, m.UserName, m.Role, m.Content, m.PlatformMsgID, m.Mentioned).
		Scan(&m.ID, &m.CreatedAt)
}

// GroupHistoryQuery 群背景的时间范围与已出现在本轮输入中的消息。
type GroupHistoryQuery struct {
	Chat                       ChatRef
	Since, Until               time.Time
	LastGroupID                int64
	SkipGroupIDs, SkipReplyIDs []int64
	SkipPlatformIDs            []string
	Limit                      int
}

type GroupHistoryMessage struct {
	GroupMessage
	ReplyTo string
}

// RecentGroupHistory 读取同群的入站消息与已发送的答复，优先返回最近的完整记录。
func (s *Store) RecentGroupHistory(ctx context.Context, q GroupHistoryQuery) ([]GroupHistoryMessage, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, user_id, user_name, role, content, mentioned, reply_to
		FROM (
			SELECT id, user_id, user_name, role, content, mentioned, '' AS reply_to,
				created_at, 0 AS source
			FROM group_messages
			WHERE channel = $1 AND chat_type = $2 AND chat_id = $3
				AND created_at >= $4 AND created_at <= $5
				AND ($6::bigint = 0 OR created_at < $5 OR id < $6)
				AND content <> ''
				AND NOT COALESCE(id = ANY($7::bigint[]), false)
				AND (platform_msg_id = '' OR NOT COALESCE(platform_msg_id = ANY($8::varchar[]), false))
			UNION ALL
			SELECT m.id, m.sender_id, m.sender_name, CASE m.direction WHEN 'human' THEN 'human' ELSE 'bot' END,
				m.content, false, c.user_id, m.created_at, 1
			FROM messages m JOIN conversations c ON c.id = m.conversation_id
			WHERE c.channel = $1 AND c.chat_type = $2 AND c.chat_id = $3
				AND m.created_at >= $4 AND m.created_at <= $5 AND m.direction IN ('out', 'human')
				AND m.content <> ''
				AND NOT COALESCE(m.id = ANY($9::bigint[]), false)
		) timeline ORDER BY created_at DESC, source DESC, id DESC LIMIT $10`,
		q.Chat.Channel, q.Chat.ChatType, q.Chat.ChatID, q.Since, q.Until,
		q.LastGroupID, q.SkipGroupIDs, q.SkipPlatformIDs, q.SkipReplyIDs, q.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []GroupHistoryMessage
	for rows.Next() {
		var m GroupHistoryMessage
		if err := rows.Scan(&m.ID, &m.UserID, &m.UserName, &m.Role, &m.Content, &m.Mentioned, &m.ReplyTo); err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	return list, rows.Err()
}

// GroupChats 时间线里出现过的全部群（扫描器按群推进）。
func (s *Store) GroupChats(ctx context.Context) ([]ChatRef, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT channel, chat_type, chat_id FROM group_messages ORDER BY channel, chat_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []ChatRef{}
	for rows.Next() {
		var c ChatRef
		if err := rows.Scan(&c.Channel, &c.ChatType, &c.ChatID); err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

// UnansweredCandidates 主动回复候选：(from, until] 内普通群友未 @ 机器人的消息，按时间正序。
func (s *Store) UnansweredCandidates(ctx context.Context, c ChatRef, from, until time.Time) ([]GroupMessage, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+groupMsgCols+` FROM group_messages
		WHERE channel = $1 AND chat_id = $2 AND created_at > $3 AND created_at <= $4
			AND chat_type = $5 AND role NOT IN ('owner', 'admin') AND NOT mentioned
		ORDER BY created_at, id`, c.Channel, c.ChatID, from, until, c.ChatType)
	if err != nil {
		return nil, err
	}
	return scanGroupMessages(rows)
}

// HasStaffMessageBetween (from, until] 内群主 / 管理员是否发过言。
func (s *Store) HasStaffMessageBetween(ctx context.Context, c ChatRef, from, until time.Time) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM group_messages
		WHERE channel = $1 AND chat_id = $2 AND created_at > $3 AND created_at <= $4 AND chat_type = $5 AND role IN ('owner', 'admin'))`,
		c.Channel, c.ChatID, from, until, c.ChatType).Scan(&ok)
	return ok, err
}

// GroupWindow 反思窗口：cursor 之前的 pre 条作上下文 + (cursor, until] 内最多 max 条，按时间正序。
func (s *Store) GroupWindow(ctx context.Context, c ChatRef, cursor, until time.Time, pre, max int) ([]GroupMessage, error) {
	rows, err := s.pool.Query(ctx, `(SELECT `+groupMsgCols+` FROM (SELECT `+groupMsgCols+` FROM group_messages
			WHERE channel = $1 AND chat_id = $2 AND created_at <= $3 ORDER BY created_at DESC, id DESC LIMIT $5) pre)
		UNION ALL
		(SELECT `+groupMsgCols+` FROM group_messages
			WHERE channel = $1 AND chat_id = $2 AND created_at > $3 AND created_at <= $4 ORDER BY created_at, id LIMIT $6)
		ORDER BY created_at, id`, c.Channel, c.ChatID, cursor, until, pre, max)
	if err != nil {
		return nil, err
	}
	return scanGroupMessages(rows)
}

// ChatFloor 某个群里晚于 After 的时间线还有用（问题排行尚未归类到那里），清理时保留。
type ChatFloor struct {
	Chat  string // channel:chatId
	After time.Time
}

// PruneGroupMessages 删除早于 before 的群时间线，keep 里各群晚于 After 的除外。
func (s *Store) PruneGroupMessages(ctx context.Context, before time.Time, keep []ChatFloor) (int64, error) {
	chats, afters := make([]string, len(keep)), make([]time.Time, len(keep))
	for i, f := range keep {
		chats[i], afters[i] = f.Chat, f.After
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM group_messages g WHERE g.created_at < $1
		AND NOT EXISTS (SELECT 1 FROM unnest($2::text[], $3::timestamptz[]) AS f(chat, after)
			WHERE f.chat = g.channel || ':' || g.chat_id AND g.created_at > f.after)`, before, chats, afters)
	return tag.RowsAffected(), err
}

type GroupChatStat struct {
	ChatRef
	Title    string    `json:"title"`
	Messages int       `json:"messages"`
	LastAt   time.Time `json:"lastAt"`
}

// GroupChatStats 每个群的时间线条数、最近消息时间与群名（取自会话表）。
func (s *Store) GroupChatStats(ctx context.Context) ([]GroupChatStat, error) {
	rows, err := s.pool.Query(ctx, `SELECT g.channel, min(g.chat_type), g.chat_id, count(*), max(g.created_at),
			COALESCE((SELECT c.title FROM conversations c WHERE c.channel = g.channel AND c.chat_id = g.chat_id AND c.title <> ''
				ORDER BY c.last_message_at DESC LIMIT 1), '')
		FROM group_messages g GROUP BY g.channel, g.chat_id ORDER BY max(g.created_at) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []GroupChatStat{}
	for rows.Next() {
		var st GroupChatStat
		if err := rows.Scan(&st.Channel, &st.ChatType, &st.ChatID, &st.Messages, &st.LastAt, &st.Title); err != nil {
			return nil, err
		}
		list = append(list, st)
	}
	return list, rows.Err()
}

// KnownUserName 同一渠道下某用户最近一次出现的昵称（入群欢迎拿不到昵称时兜底）。
func (s *Store) KnownUserName(ctx context.Context, channel, userID string) string {
	var name string
	_ = s.pool.QueryRow(ctx, `SELECT user_name FROM (
			SELECT user_name, last_message_at AS at FROM conversations WHERE channel = $1 AND user_id = $2 AND user_name <> ''
			UNION ALL
			SELECT user_name, created_at FROM group_messages WHERE channel = $1 AND user_id = $2 AND user_name <> ''
		) t ORDER BY at DESC LIMIT 1`, channel, userID).Scan(&name)
	return name
}

// ── 扫描游标 ──

// Cursor 读游标；不存在返回 ok=false。
func (s *Store) Cursor(ctx context.Context, key string) (at time.Time, ok bool, err error) {
	err = s.pool.QueryRow(ctx, `SELECT at FROM poller_cursors WHERE key = $1`, key).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return at, err == nil, err
}

func (s *Store) SetCursor(ctx context.Context, key string, at time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO poller_cursors (key, at) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET at = EXCLUDED.at, updated_at = now()`, key, at)
	return err
}

// CursorsByPrefix key → (游标时间, 最近一次推进时间)。
func (s *Store) CursorsByPrefix(ctx context.Context, prefix string) (map[string][2]time.Time, error) {
	rows, err := s.pool.Query(ctx, `SELECT key, at, updated_at FROM poller_cursors WHERE starts_with(key, $1)`, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][2]time.Time{}
	for rows.Next() {
		var k string
		var at, upd time.Time
		if err := rows.Scan(&k, &at, &upd); err != nil {
			return nil, err
		}
		out[k] = [2]time.Time{at, upd}
	}
	return out, rows.Err()
}

// ── 主动回复 ──

type ProactiveReply struct {
	ID        int64     `json:"id"`
	Channel   string    `json:"channel"`
	ChatID    string    `json:"chatId"`
	UserID    string    `json:"userId"`
	UserName  string    `json:"userName"`
	Question  string    `json:"question"`
	Answer    string    `json:"answer"`
	Quality   string    `json:"quality"`
	CreatedAt time.Time `json:"createdAt"`
}

func (s *Store) AddProactiveReply(ctx context.Context, r ProactiveReply) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO proactive_replies (channel, chat_id, user_id, user_name, question, answer)
		VALUES ($1, $2, $3, $4, $5, $6)`, r.Channel, r.ChatID, r.UserID, r.UserName, r.Question, r.Answer)
	return err
}

func (s *Store) ListProactiveReplies(ctx context.Context, limit int) ([]ProactiveReply, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, channel, chat_id, user_id, user_name, question, answer, quality, created_at
		FROM proactive_replies ORDER BY created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []ProactiveReply{}
	for rows.Next() {
		var r ProactiveReply
		if err := rows.Scan(&r.ID, &r.Channel, &r.ChatID, &r.UserID, &r.UserName, &r.Question, &r.Answer, &r.Quality, &r.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}

// ProactiveCounts 每个群的主动回复次数，key = channel:chatId。
func (s *Store) ProactiveCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.pool.Query(ctx, `SELECT channel || ':' || chat_id, count(*) FROM proactive_replies GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

func (s *Store) SetProactiveQuality(ctx context.Context, id int64, quality string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE proactive_replies SET quality = $2 WHERE id = $1`, id, quality)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// ConversationByKey 按会话键查会话（不存在返回 ErrNotFound）。
func (s *Store) ConversationByKey(ctx context.Context, channel, chatID, userID string) (Conversation, error) {
	var c Conversation
	err := scanConv(s.pool.QueryRow(ctx, `SELECT `+convCols+` FROM conversations
		WHERE channel = $1 AND chat_id = $2 AND user_id = $3`, channel, chatID, userID), &c)
	return c, notFound(err)
}

// RepliedSince 会话在 since 之后是否有过机器人 / 人工回复（主动回复据此判断主流程已答过）。
func (s *Store) RepliedSince(ctx context.Context, convID int64, since time.Time) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM messages
		WHERE conversation_id = $1 AND direction IN ('out', 'human') AND created_at > $2)`, convID, since).Scan(&ok)
	return ok, err
}

// PruneProactive 清理早于 before 的主动回复记录。
func (s *Store) PruneProactive(ctx context.Context, before time.Time) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM proactive_replies WHERE created_at < $1`, before)
	return err
}

// ── 入群申请 ──

type JoinRequestRecord struct {
	ID          int64     `json:"id"`
	Channel     string    `json:"channel"`
	ChatID      string    `json:"chatId"`
	ChatTitle   string    `json:"chatTitle"`
	UserID      string    `json:"userId"`
	UserName    string    `json:"userName"`
	Answer      string    `json:"answer"`
	ExtractedID string    `json:"extractedId"`
	Decision    string    `json:"decision"`
	Detail      string    `json:"detail"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

const (
	JoinApproved = "approved"
	JoinDeclined = "declined"
	JoinPending  = "pending"
	JoinAuto     = "auto"
	JoinFailed   = "failed"
	// JoinAwaiting 已私聊申请人索取验证答案，等待回复（TG）
	JoinAwaiting = "awaiting"
)

func (s *Store) AddJoinRequest(ctx context.Context, r *JoinRequestRecord) error {
	return s.pool.QueryRow(ctx, `INSERT INTO join_requests (channel, chat_id, user_id, user_name, answer, extracted_id, decision, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id, created_at`,
		r.Channel, r.ChatID, r.UserID, r.UserName, r.Answer, r.ExtractedID, r.Decision, r.Detail).Scan(&r.ID, &r.CreatedAt)
}

// UpdateJoinRequest 等待回复的申请拿到结果后回写。
func (s *Store) UpdateJoinRequest(ctx context.Context, r JoinRequestRecord) error {
	_, err := s.pool.Exec(ctx, `UPDATE join_requests SET answer = $2, extracted_id = $3, decision = $4, detail = $5, updated_at = now() WHERE id = $1`,
		r.ID, r.Answer, r.ExtractedID, r.Decision, r.Detail)
	return err
}

// JoinWait 等待申请人私聊回答的入群申请（join_pending 表）。
type JoinWait struct {
	Channel   string
	UserID    string
	ChatID    string
	ChatTitle string
	UserName  string
	RequestID string
	Bio       string
	RecordID  int64
	ExpiresAt time.Time
}

// PutJoinPending 登记等待回答的申请；同一人对同一群重复申请以最新为准。
func (s *Store) PutJoinPending(ctx context.Context, p JoinWait) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO join_pending (channel, user_id, chat_id, chat_title, user_name, request_id, bio, record_id, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (channel, user_id, chat_id) DO UPDATE SET chat_title = EXCLUDED.chat_title, user_name = EXCLUDED.user_name,
			request_id = EXCLUDED.request_id, bio = EXCLUDED.bio, record_id = EXCLUDED.record_id, created_at = now(), expires_at = EXCLUDED.expires_at`,
		p.Channel, p.UserID, p.ChatID, p.ChatTitle, p.UserName, p.RequestID, p.Bio, p.RecordID, p.ExpiresAt)
	return err
}

// PeekJoinPending 某人最近一条未过期的待回答申请；没有返回 ok=false。
func (s *Store) PeekJoinPending(ctx context.Context, channel, userID string) (JoinWait, bool, error) {
	p, err := scanJoinPending(s.pool.QueryRow(ctx, `SELECT `+joinPendingCols+` FROM join_pending
		WHERE channel = $1 AND user_id = $2 AND expires_at > now() ORDER BY created_at DESC LIMIT 1`, channel, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return JoinWait{}, false, nil
	}
	return p, err == nil, err
}

// ExpiredJoinPending 已过期的待回答申请（最多 limit 条）。
func (s *Store) ExpiredJoinPending(ctx context.Context, limit int) ([]JoinWait, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+joinPendingCols+` FROM join_pending WHERE expires_at <= now() ORDER BY expires_at LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []JoinWait
	for rows.Next() {
		p, err := scanJoinPending(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	return list, rows.Err()
}

// DeleteJoinPending 摘掉待回答记录；返回是否真的删到了（回复与超时扫描可能同时到，只有删到的一方继续处理）。
func (s *Store) DeleteJoinPending(ctx context.Context, channel, userID, chatID string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM join_pending WHERE channel = $1 AND user_id = $2 AND chat_id = $3`, channel, userID, chatID)
	return tag.RowsAffected() > 0, err
}

const joinPendingCols = `channel, user_id, chat_id, chat_title, user_name, request_id, bio, record_id, expires_at`

func scanJoinPending(row pgx.Row) (JoinWait, error) {
	var p JoinWait
	err := row.Scan(&p.Channel, &p.UserID, &p.ChatID, &p.ChatTitle, &p.UserName, &p.RequestID, &p.Bio, &p.RecordID, &p.ExpiresAt)
	return p, err
}

func (s *Store) ListJoinRequests(ctx context.Context, page, size int) ([]JoinRequestRecord, int, error) {
	var total int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM join_requests`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `SELECT j.id, j.channel, j.chat_id,
			COALESCE((SELECT c.title FROM conversations c WHERE c.channel = j.channel AND c.chat_id = j.chat_id AND c.title <> ''
				ORDER BY c.last_message_at DESC LIMIT 1), ''),
			j.user_id, j.user_name, j.answer, j.extracted_id, j.decision, j.detail, j.created_at, j.updated_at
		FROM join_requests j ORDER BY j.created_at DESC LIMIT $1 OFFSET $2`, size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	list := []JoinRequestRecord{}
	for rows.Next() {
		var r JoinRequestRecord
		if err := rows.Scan(&r.ID, &r.Channel, &r.ChatID, &r.ChatTitle, &r.UserID, &r.UserName, &r.Answer,
			&r.ExtractedID, &r.Decision, &r.Detail, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, 0, err
		}
		list = append(list, r)
	}
	return list, total, rows.Err()
}

// ChatUser 某群里的一个已知用户。
type ChatUser struct {
	UserID   string `json:"userId"`
	UserName string `json:"userName"`
}

// LatestChatUser 群里最近发过言的用户（取自会话表）；没有返回 ErrNotFound。
func (s *Store) LatestChatUser(ctx context.Context, channel, chatID string) (ChatUser, error) {
	var u ChatUser
	err := s.pool.QueryRow(ctx, `SELECT user_id, user_name FROM conversations
		WHERE channel = $1 AND chat_id = $2 AND chat_type = 'group' ORDER BY last_message_at DESC LIMIT 1`, channel, chatID).
		Scan(&u.UserID, &u.UserName)
	return u, notFound(err)
}

type GroupChat struct {
	Channel string    `json:"channel"`
	ChatID  string    `json:"chatId"`
	Title   string    `json:"title"`
	LastAt  time.Time `json:"lastAt"`
}

// FillGroupTitle 给还没有群名的群会话补上群名（后台查到群名时顺手写回，会话列表也能显示）。
func (s *Store) FillGroupTitle(ctx context.Context, channel, chatID, title string) error {
	_, err := s.pool.Exec(ctx, `UPDATE conversations SET title = $3
		WHERE channel = $1 AND chat_id = $2 AND chat_type = 'group' AND title = ''`, channel, chatID, title)
	return err
}

// KnownGroups 出现过会话的群（后台选择测试目标用）。
func (s *Store) KnownGroups(ctx context.Context) ([]GroupChat, error) {
	rows, err := s.pool.Query(ctx, `SELECT channel, chat_id, max(title), max(last_message_at) FROM conversations
		WHERE chat_type = 'group' GROUP BY channel, chat_id ORDER BY max(last_message_at) DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []GroupChat{}
	for rows.Next() {
		var g GroupChat
		if err := rows.Scan(&g.Channel, &g.ChatID, &g.Title, &g.LastAt); err != nil {
			return nil, err
		}
		list = append(list, g)
	}
	return list, rows.Err()
}
