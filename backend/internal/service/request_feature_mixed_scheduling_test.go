//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// anthropic / gemini 分组在负载批量查询关闭时走混合调度的旧选号路径。这里声明读不了
// Office 文档的账号优先级更高，否决失效时它会被先选中。
type requestFeatureMixedFixture struct {
	svc      *GatewayService
	cache    *mockGatewayCacheForPlatform
	groupID  *int64
	platform string
	model    string
}

// requestFeatureMixedVariant：模型路由只对 anthropic 目标平台生效，路由分支用 anthropic 分组走到。
type requestFeatureMixedVariant struct {
	name     string
	platform string
	model    string
	routed   bool
}

var requestFeatureMixedVariants = []requestFeatureMixedVariant{
	{"gemini", PlatformGemini, requestFeatureTestModel, false},
	{"anthropic", PlatformAnthropic, "claude-sonnet-4-5", false},
	{"anthropic with model routing", PlatformAnthropic, "claude-sonnet-4-5", true},
}

const (
	requestFeatureMixedDeclared   = int64(1)
	requestFeatureMixedUndeclared = int64(2)
)

func newRequestFeatureMixedFixture(variant requestFeatureMixedVariant, sessionBindings map[string]int64, accountIDs ...int64) *requestFeatureMixedFixture {
	if len(accountIDs) == 0 {
		accountIDs = []int64{requestFeatureMixedDeclared, requestFeatureMixedUndeclared}
	}
	var groupID *int64
	var groupRepo *mockGroupRepoForGateway
	var memberships []AccountGroup
	if variant.routed {
		id := int64(41)
		groupID = &id
		memberships = []AccountGroup{{GroupID: id}}
		groupRepo = &mockGroupRepoForGateway{groups: map[int64]*Group{id: {
			ID: id, Name: "request-feature-routed", Platform: variant.platform, Status: StatusActive, Hydrated: true,
			ModelRoutingEnabled: true,
			ModelRouting:        map[string][]int64{variant.model: {requestFeatureMixedDeclared, requestFeatureMixedUndeclared}},
		}}}
	}
	repo := &mockAccountRepoForPlatform{accountsByID: map[int64]*Account{}}
	for _, id := range accountIDs {
		account := Account{ID: id, Platform: variant.platform, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, AccountGroups: memberships}
		if id == requestFeatureMixedDeclared {
			account.Priority = 1
			account.Extra = map[string]any{AccountExtraUnsupportedRequestFeatures: []any{RequestFeatureOfficeDocument}}
		} else {
			account.Priority = 10
		}
		repo.accounts = append(repo.accounts, account)
	}
	for i := range repo.accounts {
		repo.accountsByID[repo.accounts[i].ID] = &repo.accounts[i]
	}
	if sessionBindings == nil {
		sessionBindings = map[string]int64{}
	}
	cache := &mockGatewayCacheForPlatform{sessionBindings: sessionBindings}
	svc := &GatewayService{accountRepo: repo, cache: cache, cfg: testConfig()}
	if groupRepo != nil {
		svc.groupRepo = groupRepo
	}
	return &requestFeatureMixedFixture{svc: svc, cache: cache, groupID: groupID, platform: variant.platform, model: variant.model}
}

func (f *requestFeatureMixedFixture) selectAccount(ctx context.Context, sessionHash string, excluded map[int64]struct{}) (*Account, error) {
	return f.svc.selectAccountWithMixedScheduling(ctx, f.groupID, sessionHash, f.model, excluded, f.platform)
}

func TestSelectAccountWithMixedScheduling_RequestFeature(t *testing.T) {
	office := WithRequestFeatures(context.Background(), []string{RequestFeatureOfficeDocument})
	plain := context.Background()

	for _, variant := range requestFeatureMixedVariants {
		t.Run(variant.name, func(t *testing.T) {
			if variant.routed {
				f := newRequestFeatureMixedFixture(variant, nil)
				require.NotEmpty(t, f.svc.routingAccountIDsForRequest(plain, f.groupID, f.model, f.platform), "这一组用例要走到模型路由分支")
			}

			t.Run("office request skips the declared account", func(t *testing.T) {
				f := newRequestFeatureMixedFixture(variant, nil)
				account, err := f.selectAccount(office, "", nil)
				require.NoError(t, err)
				require.Equal(t, requestFeatureMixedUndeclared, account.ID)
			})

			t.Run("other requests still use it first", func(t *testing.T) {
				f := newRequestFeatureMixedFixture(variant, nil)
				account, err := f.selectAccount(plain, "", nil)
				require.NoError(t, err)
				require.Equal(t, requestFeatureMixedDeclared, account.ID)
			})

			t.Run("office request leaves no account when the other one already failed", func(t *testing.T) {
				f := newRequestFeatureMixedFixture(variant, nil)
				account, err := f.selectAccount(office, "", map[int64]struct{}{requestFeatureMixedUndeclared: {}})
				require.ErrorIs(t, err, ErrNoAvailableAccounts)
				require.Nil(t, account)

				account, err = f.selectAccount(plain, "", map[int64]struct{}{requestFeatureMixedUndeclared: {}})
				require.NoError(t, err)
				require.Equal(t, requestFeatureMixedDeclared, account.ID, "不带文档的请求照常换到它")
			})

			t.Run("office request leaves a session bound to the declared account", func(t *testing.T) {
				f := newRequestFeatureMixedFixture(variant, map[string]int64{"s-sticky": requestFeatureMixedDeclared})
				account, err := f.selectAccount(office, "s-sticky", nil)
				require.NoError(t, err)
				require.Equal(t, requestFeatureMixedUndeclared, account.ID, "会话粘在声明承接不了的账号上，但这一笔带 Office 文档")
				require.Equal(t, requestFeatureMixedUndeclared, f.cache.sessionBindings["s-sticky"], "会话改绑到能承接的账号")
			})

			t.Run("other requests keep the session where it is", func(t *testing.T) {
				f := newRequestFeatureMixedFixture(variant, map[string]int64{"s-sticky": requestFeatureMixedDeclared})
				account, err := f.selectAccount(plain, "s-sticky", nil)
				require.NoError(t, err)
				require.Equal(t, requestFeatureMixedDeclared, account.ID)
				require.Equal(t, requestFeatureMixedDeclared, f.cache.sessionBindings["s-sticky"])
			})

			t.Run("a session on another account is not disturbed", func(t *testing.T) {
				f := newRequestFeatureMixedFixture(variant, map[string]int64{"s-sticky": requestFeatureMixedUndeclared})
				account, err := f.selectAccount(office, "s-sticky", nil)
				require.NoError(t, err)
				require.Equal(t, requestFeatureMixedUndeclared, account.ID)
			})
		})
	}

	// 这条路径上否决不依赖模型名：没有模型名的选号同样跳过声明承接不了的账号。
	t.Run("without a model name", func(t *testing.T) {
		variant := requestFeatureMixedVariant{"gemini", PlatformGemini, "", false}
		f := newRequestFeatureMixedFixture(variant, map[string]int64{"s-sticky": requestFeatureMixedDeclared})
		account, err := f.selectAccount(office, "s-sticky", nil)
		require.NoError(t, err)
		require.Equal(t, requestFeatureMixedUndeclared, account.ID)

		f = newRequestFeatureMixedFixture(variant, nil, requestFeatureMixedDeclared)
		account, err = f.selectAccount(office, "", nil)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
		require.Nil(t, account)

		account, err = f.selectAccount(plain, "", nil)
		require.NoError(t, err)
		require.Equal(t, requestFeatureMixedDeclared, account.ID)
	})
}
