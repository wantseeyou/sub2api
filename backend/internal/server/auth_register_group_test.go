package server_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/enttest"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

// TestRegisterGroupReview 验证注册响应、管理员视图、专属组授权与人工启用前后的登录状态。
func TestRegisterGroupReview(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file:register_group?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	client := enttest.NewClient(t, enttest.WithOptions(dbent.Driver(entsql.OpenDB(dialect.SQLite, db))))
	group := client.Group.Create().SetName("研发专属").SetIsExclusive(true).SaveX(ctx)
	cfg := &config.Config{JWT: config.JWTConfig{Secret: "test-secret", ExpireHour: 1}}
	settings := repository.NewSettingRepository(client)
	require.NoError(t, settings.SetMultiple(ctx, map[string]string{
		service.SettingKeyRegistrationEnabled:      "true",
		service.SettingKeyRegistrationGroupEnabled: "true",
		service.SettingKeyRegistrationGroupIDs:     fmt.Sprintf("[%d]", group.ID),
	}))
	svc := service.NewSettingService(settings, cfg)
	svc.SetDefaultSubscriptionGroupReader(repository.NewGroupRepository(client, db))
	users := repository.NewUserRepository(client, db)
	auth := service.NewAuthService(client, users, nil, nil, cfg, svc, nil, nil, nil, nil, nil, nil, nil)
	authHandler := handler.NewAuthHandler(cfg, auth, nil, svc, nil, nil, nil, nil)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := fmt.Sprintf(`{"email":"review@example.com","password":"password","username":" 张三 ","group_ids":[%d]}`, group.ID)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(body))
	authHandler.Register(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var response map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.JSONEq(t, `{"pending_review":true}`, string(response["data"]))

	user, err := users.GetByEmail(ctx, "review@example.com")
	require.NoError(t, err)
	require.Equal(t, "张三", user.Username)
	require.Equal(t, service.StatusDisabled, user.Status)
	require.Nil(t, user.LastLoginAt)
	require.Equal(t, []int64{group.ID}, user.AllowedGroups)
	require.Contains(t, dto.UserFromServiceAdmin(user).Notes, group.Name)
	token, _, err := auth.Login(ctx, user.Email, "password")
	require.ErrorIs(t, err, service.ErrUserNotActive)
	require.Empty(t, token)

	client.User.UpdateOneID(user.ID).SetStatus(service.StatusActive).ExecX(ctx)
	token, approved, err := auth.Login(ctx, user.Email, "password")
	require.NoError(t, err)
	require.NotEmpty(t, token)
	require.True(t, approved.CanBindGroup(group.ID, true))
}
