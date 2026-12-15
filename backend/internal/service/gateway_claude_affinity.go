package service

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// ClaudeCodeAffinityCache 为父子绑定提供同组批量查询和首次占用，不改变普通网关缓存的接口。
type ClaudeCodeAffinityCache interface {
	// GetClaudeCodeBinding 优先返回自身账号，第二个返回值表示是否继承自可选的父键。
	GetClaudeCodeBinding(ctx context.Context, key, parentKey string) (int64, bool, error)
	// CreateClaudeCodeBinding 仅在成功创建缺失的键时返回 true，已有同值也不算创建。
	CreateClaudeCodeBinding(ctx context.Context, key string, accountID int64, ttl time.Duration) (bool, error)
	// CommitClaudeCodeBinding 仅允许填空、同值续期或替换指定旧账号，保留其他请求的新绑定。
	CommitClaudeCodeBinding(ctx context.Context, key string, accountID, previousID int64, ttl time.Duration) error
}

// ClaudeCodeAffinity 记录单次 Claude Code 请求读到的绑定，只用于本地选号，不替换会话配额或上游身份。
type ClaudeCodeAffinity struct {
	preferredID   int64                   // 选号首选账号：先取自身绑定，首次子任务再继承主账号。
	groupID       int64                   // 读取时的分组，跨组重选不得复用。
	key           string                  // 当前请求唯一可写的会话键，按分组和用户隔离。
	child         bool                    // 子任务分流成功后可迁移自身绑定。
	boundID       int64                   // 本键最初的值；继承主账号时仍为零。
	provisionalID int64                   // 本请求准入后首次占用的账号，成功换号后允许替换。
	cache         ClaudeCodeAffinityCache // 支持原子条件写入的共享缓存。
}

// claudeAffinityKey 将只读的选号信息限制在当前请求的调度链中。
type claudeAffinityKey struct{}

// claudeCodeSessionIDs 优先采用客户端明确声明的会话和代理；没有父子关系时不把普通 metadata 当成子任务。
func claudeCodeSessionIDs(c *gin.Context, metadata string) (root, agent string) {
	root = ClaudeCodeSessionIDFromHeader(c)
	agent = sanitizeSessionID(c.GetHeader("X-Claude-Code-Agent-Id"))
	if root != "" && agent != "" {
		return root, agent
	}
	uid := ParseMetadataUserID(metadata)
	if uid == nil {
		return root, agent
	}
	session := sanitizeSessionID(uid.SessionID)
	// 只在调度层读取父会话，不改变上游 metadata 的解析、重写和序列化契约。
	var parent string
	if uid.IsNewFormat {
		parent = sanitizeSessionID(gjson.Get(metadata, "parent_session_id").Str)
	}
	root = cmp.Or(root, parent, session)
	if agent == "" && parent != "" && session != root {
		agent = session
	}
	return root, agent
}

// ResolveClaudeCodeAffinity 在原生 Anthropic 路径按用户、分组预取绑定；返回 nil 时沿用普通调度。
func (s *GatewayService) ResolveClaudeCodeAffinity(c *gin.Context, apiKey *APIKey, metadata string) *ClaudeCodeAffinity {
	ctx := c.Request.Context()
	if !IsClaudeCodeClient(ctx) || apiKey.UserID <= 0 || GenericCompositePoolActive(ctx) {
		return nil
	}
	platform := QuotaPlatform(ctx, apiKey)
	if platform == "" && apiKey.GroupID == nil {
		// 与选号器一致，无分组且未指定目标时默认走原生 Anthropic。
		platform = PlatformAnthropic
	}
	if platform != PlatformAnthropic {
		return nil
	}
	cache, ok := s.cache.(ClaudeCodeAffinityCache)
	if !ok {
		return nil
	}
	root, agent := claudeCodeSessionIDs(c, metadata)
	if root == "" {
		return nil
	}
	groupID := derefGroupID(apiKey.GroupID)
	key := strconv.FormatInt(groupID, 10) + ":" + strconv.FormatInt(apiKey.UserID, 10) + ":" + s.hashContent(root)
	a := &ClaudeCodeAffinity{groupID: groupID, key: key, child: agent != "", cache: cache}
	var parentKey string
	if a.child {
		parentKey = key
		a.key += ":" + s.hashContent(agent)
	}
	id, inherited, err := cache.GetClaudeCodeBinding(ctx, a.key, parentKey)
	// 读失败不猜测旧值，也不退回到未隔离的旧键。后续只允许填空。
	if err != nil {
		if !errors.Is(err, ErrStickySessionNotFound) {
			slog.Warn("sticky.claude_lookup_failed", "group_id", a.groupID, "error", err)
		}
		return a
	}
	a.preferredID = id
	if !inherited {
		a.boundID = id
	}
	return a
}

// BoundAccountID 返回本会话原有的绑定；首次继承仅用于选号，不能触发已有会话的故障切换计费。
func (a *ClaudeCodeAffinity) BoundAccountID() int64 {
	if a == nil {
		return 0
	}
	return a.boundID
}

// Prefers 判断账号是否为本次 Claude Code 请求的原绑定或首次继承的主账号。
func (a *ClaudeCodeAffinity) Prefers(accountID int64) bool {
	return a != nil && accountID > 0 && a.preferredID == accountID
}

// canUseStickyReserve 禁止仅继承主账号的新子任务使用已有会话的 RPM 和窗口预留额度。
func canUseStickyReserve(ctx context.Context, accountID int64) bool {
	a, _ := ctx.Value(claudeAffinityKey{}).(*ClaudeCodeAffinity)
	return a == nil || a.boundID == accountID
}

// SelectionContext 仅向选号器传入本次预取结果，包括未命中；空接收者保留原调度路径。
func (a *ClaudeCodeAffinity) SelectionContext(ctx context.Context) context.Context {
	if a == nil {
		return ctx
	}
	return context.WithValue(ctx, claudeAffinityKey{}, a)
}

// claudeAffinityForGroup 避免将原分组的首选账号和写保护带入其他分组。
func claudeAffinityForGroup(ctx context.Context, groupID *int64) *ClaudeCodeAffinity {
	a, _ := ctx.Value(claudeAffinityKey{}).(*ClaudeCodeAffinity)
	if a != nil && a.groupID == derefGroupID(groupID) {
		return a
	}
	return nil
}

// legacyStickyAccountID 让非批量调度和计数请求也能使用同一份父子绑定快照。
func (s *GatewayService) legacyStickyAccountID(ctx context.Context, groupID *int64, sessionHash string) (int64, error) {
	if a := claudeAffinityForGroup(ctx, groupID); a != nil {
		return a.preferredID, nil
	}
	return s.cache.GetSessionAccountID(ctx, derefGroupID(groupID), sessionHash)
}

// BindOnAdmission 仅为新会话抢占空键，使首轮仍在流式转发时启动的子任务也能继承账号。
func (a *ClaudeCodeAffinity) BindOnAdmission(ctx context.Context, accountID int64) error {
	if a.boundID != 0 || a.provisionalID != 0 {
		return nil
	}
	bound, err := a.cache.CreateClaudeCodeBinding(ctx, a.key, accountID, stickySessionTTL)
	if err == nil && bound {
		a.provisionalID = accountID
	}
	return err
}

// CommitClaudeCodeAffinity 按实际成功账号续期或迁移；条件写仅允许替换本请求看到的旧值或首次准入值。
func (s *GatewayService) CommitClaudeCodeAffinity(ctx context.Context, a *ClaudeCodeAffinity, accountID int64) error {
	// 只有已绑定的主会话换号时才需要复核旧账号；分流的子任务始终只更新自己的键。
	if !a.child && a.boundID > 0 && a.boundID != accountID {
		invalid, err := s.claudeBindingInvalid(ctx, a)
		if err != nil || !invalid {
			return err
		}
	}
	return a.cache.CommitClaudeCodeBinding(ctx, a.key, accountID, cmp.Or(a.boundID, a.provisionalID), stickySessionTTL)
}

// claudeBindingInvalid 只认明确删除、禁用、到期或移出分组；临时冷却和模型限制保留主绑定。
func (s *GatewayService) claudeBindingInvalid(ctx context.Context, a *ClaudeCodeAffinity) (bool, error) {
	// 读取完整账号而非可调度候选集，避免把临时过滤误判为失效或再次触发调度阈值处理。
	var old *Account
	var err error
	if s.schedulerSnapshot != nil {
		old, err = s.schedulerSnapshot.GetAccount(ctx, a.boundID)
	} else {
		old, err = s.accountRepo.GetByID(ctx, a.boundID)
	}
	if errors.Is(err, ErrAccountNotFound) {
		return true, nil
	}
	if err != nil || old == nil {
		return false, err
	}
	expired := old.AutoPauseOnExpired && old.ExpiresAt != nil && !time.Now().Before(*old.ExpiresAt)
	removed := !s.cfg.UsesSharedSimpleModePool() && a.groupID > 0 && !old.matchesSchedulingGroup(&a.groupID)
	return !old.IsActive() || !old.Schedulable || expired || removed, nil
}
