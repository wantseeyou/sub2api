package routes

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestCompositeSameKeyRoutesDifferentModels 验证同一 Key、同一入口可按模型切换平台且不更改分组身份。
func TestCompositeSameKeyRoutesDifferentModels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(42)
	key := &service.APIKey{ID: 7, GroupID: &groupID, Group: &service.Group{ID: groupID, Platform: service.PlatformComposite}}
	platforms := []string{service.PlatformOpenAI, service.PlatformAnthropic, service.PlatformGemini, service.PlatformGrok}
	routes := make([]service.CompositeModelRoute, 0, len(platforms))
	for _, platform := range platforms {
		routes = append(routes, service.CompositeModelRoute{
			GroupID: groupID, PublicModel: "team-" + platform, UpstreamModel: "upstream-" + platform,
			TargetPlatform: platform, MatchType: service.CompositeRouteMatchExact, Endpoint: service.CompositeRouteEndpointAny, Enabled: true,
		})
	}
	resolver := service.NewCompositeRouteResolver(compositeRouteRepoStub{routes: routes})
	resolver.SetModelOwnershipResolver(func(context.Context, int64, string) (service.CompositeModelOwnership, error) {
		return service.CompositeModelOwnership{}, nil
	})
	router := gin.New()
	router.Use(func(c *gin.Context) {
		require.Equal(t, "Bearer sk-test-same-key", c.GetHeader("Authorization"))
		c.Set(string(middleware.ContextKeyAPIKey), key)
		c.Next()
	})
	router.Use(compositeTargetPlatformMiddleware(resolver))
	for _, path := range []string{"/v1/responses", "/v1/chat/completions", "/v1/messages"} {
		router.POST(path, func(c *gin.Context) {
			got, ok := middleware.GetAPIKeyFromContext(c)
			require.True(t, ok)
			require.Same(t, key, got)
			require.Equal(t, groupID, *got.GroupID)
			body, err := io.ReadAll(c.Request.Body)
			require.NoError(t, err)
			c.JSON(http.StatusOK, gin.H{"platform": getGroupPlatform(c), "model": gjson.GetBytes(body, "model").String()})
		})
		for _, platform := range platforms {
			t.Run(path+"/"+platform, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"model":"team-%s","input":"hi"}`, platform)))
				req.Header.Set("Authorization", "Bearer sk-test-same-key")
				req.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, req)
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Equal(t, platform, gjson.GetBytes(recorder.Body.Bytes(), "platform").String())
				require.Equal(t, "upstream-"+platform, gjson.GetBytes(recorder.Body.Bytes(), "model").String())
			})
		}
	}
}
