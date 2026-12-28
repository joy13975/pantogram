package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	_ "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"
	"github.com/tidwall/gjson"
)

const subscriptionQuotaCacheLifetime = time.Minute

func subscriptionQuotaPolicy(_ context.Context, result auth.Result) auth.Result {
	if result.Error != nil && result.Error.HTTPStatus == http.StatusTooManyRequests {
		kind := gjson.Get(result.Error.Message, "error.type").String()
		if (result.Provider == "codex" && kind == "usage_limit_reached") || (result.Provider == "claude" && kind == "rate_limit_error") {
			// Providers can reset quota externally without notifying this negative cache.
			if result.RetryAfter == nil || *result.RetryAfter > subscriptionQuotaCacheLifetime {
				retry := subscriptionQuotaCacheLifetime
				result.RetryAfter = &retry
			}
		}
	}

	return result
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	path := flag.String("config", "", "CLIProxyAPI configuration file")
	flag.Parse()
	cfg, err := config.LoadConfig(*path)
	if err != nil {
		log.Fatal(err)
	}
	builder, _, err := proxyBuilder(ctx, cfg, *path)
	if err != nil {
		log.Fatal(err)
	}
	svc, err := builder.Build()
	if err != nil {
		log.Fatal(err)
	}

	if err := svc.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

func proxyBuilder(ctx context.Context, cfg *config.Config, path string) (*cliproxy.Builder, *quotaBalancer, error) {
	quotas, err := loadBalancer(filepath.Join(filepath.Dir(path), "routing.json"))
	if err != nil {
		return nil, nil, err
	}
	router := &helperRouter{directory: filepath.Join(filepath.Dir(path), "session-routing"), models: func() []string {
		var ids []string
		for _, model := range cliproxy.GlobalModelRegistry().GetAvailableModels("claude") {
			if id, ok := model["id"].(string); ok {
				ids = append(ids, id)
			}
		}
		return ids
	}}
	router.quotas = quotas
	quotas.context = ctx
	router.search = &requestySearch{configPath: path}
	gin.SetMode(gin.ReleaseMode)
	accessManager := access.NewManager()
	cliproxy.SetGlobalModelRegistryHook(quotas)
	builder := cliproxy.NewBuilder().WithConfig(cfg).WithConfigPath(path).WithRequestAccessManager(accessManager).WithResultPolicy(auth.ResultPolicyFunc(subscriptionQuotaPolicy)).WithHooks(cliproxy.Hooks{OnAfterStart: quotas.afterStart}).WithServerOptions(api.WithRouterConfigurator(func(_ *gin.Engine, h *handlers.BaseAPIHandler, _ *config.Config) {
		quotas.manager = h.AuthManager
		quotas.execute = sdkExecute(h)
		h.AuthManager.SetRoundTripperProvider(&spendGuard{budgets: quotas.policy.DailyBudgets, path: filepath.Join(filepath.Dir(path), "spend.state.json")})
		router.claude = claude.NewClaudeCodeAPIHandler(h).ClaudeMessages
	}), api.WithMiddleware(auditModelResponse, func(c *gin.Context) {
		if _, err := accessManager.Authenticate(c.Request.Context(), c.Request); err == nil {
			router.middleware(c)
		}
	}))
	return builder, quotas, nil
}
