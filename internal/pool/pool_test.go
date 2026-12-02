package pool

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/shiceai/kiro2api/internal/antigravity"
	"github.com/shiceai/kiro2api/internal/cryptox"
	"github.com/shiceai/kiro2api/internal/store"
)

type fixture struct {
	t     *testing.T
	store *store.Store
	enc   *cryptox.Cipher
	pool  *Pool
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	enc, err := cryptox.New([]byte("test-key-material"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	return &fixture{t: t, store: st, enc: enc, pool: New(st, enc)}
}

// addAccount 入库一个账号；models 为空表示目录未知。
func (f *fixture) addAccount(email, projectID, status string, models ...string) int64 {
	f.t.Helper()
	catalog := make([]antigravity.ModelInfo, 0, len(models))
	for _, m := range models {
		catalog = append(catalog, antigravity.ModelInfo{ID: m})
	}
	a := &store.Account{
		Email:        email,
		ProjectID:    projectID,
		RefreshToken: "rt-" + email,
		Status:       status,
		ModelsJSON:   antigravity.MarshalModels(catalog),
	}
	if err := f.store.CreateAccount(context.Background(), f.enc, a); err != nil {
		f.t.Fatalf("create account: %v", err)
	}
	return a.ID
}

func (f *fixture) reload() {
	f.t.Helper()
	if err := f.pool.Reload(context.Background()); err != nil {
		f.t.Fatalf("reload: %v", err)
	}
}

// pick 选一次号并立即归还名额，返回账号 ID 和解析出的模型。
func (f *fixture) pick(model, tier string) (int64, string, error) {
	f.t.Helper()
	lease, err := f.pool.Select(nil, model, tier, nil, 0)
	if err != nil {
		return 0, "", err
	}
	lease.Release()
	return lease.Account.ID, lease.Model, nil
}

// selectIDs 连续选号 n 次，返回选中的账号 ID 次数。
func (f *fixture) selectIDs(model string, n int) map[int64]int {
	f.t.Helper()
	got := map[int64]int{}
	for i := 0; i < n; i++ {
		id, _, err := f.pick(model, "medium")
		if err != nil {
			f.t.Fatalf("select %s: %v", model, err)
		}
		got[id]++
	}
	return got
}

func (f *fixture) cooldown(id int64, model string, d time.Duration) {
	f.pool.Cooldown(context.Background(), id, time.Now().Add(d), "rate_limit", model)
}

// 并发上限按账号的套餐档次取默认值：免费账号（Starter，含降档的）按 Free，Ultra 按 Ultra，Pro 和还没检查过订阅的按 Pro；
// 账号单独设了上限时用它。
func TestLimitByTier(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	subs := map[string]antigravity.Subscription{
		"free":  {PaidTier: "Antigravity Starter Quota", PaidTierID: "free-tier"},
		"down":  {PaidTier: "Antigravity Starter Quota", PaidTierID: "free-tier", DowngradedFrom: "Google AI Pro"},
		"pro":   {PaidTier: "Google AI Pro", PaidTierID: "g1-pro-tier"},
		"ultra": {PaidTier: "Google AI Ultra", PaidTierID: "g1-ultra-tier"},
	}
	ids := map[string]int64{}
	for name, s := range subs {
		ids[name] = f.addAccount(name+"@example.com", "p-"+name, store.StatusEnabled, "m")
		if err := f.store.SetAccountSubscription(ctx, ids[name], antigravity.MarshalSubscription(s)); err != nil {
			t.Fatal(err)
		}
	}
	ids["unknown"] = f.addAccount("unknown@example.com", "p-unknown", store.StatusEnabled, "m")
	f.pool.SetDefaultConcurrency(TierConcurrency{Free: 2, Pro: 6, Ultra: 12})
	f.reload()
	limits := map[int64]int{}
	for _, a := range f.pool.Accounts() {
		limits[a.ID] = f.pool.Limit(a)
	}
	for name, want := range map[string]int{"free": 2, "down": 2, "pro": 6, "ultra": 12, "unknown": 6} {
		if got := limits[ids[name]]; got != want {
			t.Errorf("%s 账号的上限应为 %d，实际 %d", name, want, got)
		}
	}

	if err := f.store.SetAccountMaxConcurrency(ctx, ids["free"], 9); err != nil {
		t.Fatal(err)
	}
	f.reload()
	for _, a := range f.pool.Accounts() {
		if a.ID == ids["free"] && f.pool.Limit(a) != 9 {
			t.Fatalf("单独设置的上限应优先：%d", f.pool.Limit(a))
		}
	}
}

// 同一模型的其它档位：带官方分组时按家族（自动分档、监控这类内部变体不算），旧目录按去掉档位后缀的名字；
// 不分档的、目录里没有的为空。
func TestSiblings(t *testing.T) {
	a := NewAccount(&store.Account{ModelsJSON: antigravity.MarshalModels([]antigravity.ModelInfo{
		{ID: "gemini-4-hydrogen-low", Family: "gemini-4-hydrogen", Listed: true},
		{ID: "gemini-4-hydrogen-high", Family: "gemini-4-hydrogen", Listed: true},
		{ID: "gemini-4-hydrogen-xhigh", Family: "gemini-4-hydrogen", Listed: true},
		{ID: "gemini-4-hydrogen-tiered-high"},
		{ID: "gemini-4-hydrogen-sonar"},
		{ID: "gemini-3-flash", Listed: true},
		{ID: "gemini-2.5-pro-low"},
		{ID: "gemini-2.5-pro-high"},
	})})
	for model, want := range map[string][]string{
		"gemini-4-hydrogen-low":   {"gemini-4-hydrogen-high", "gemini-4-hydrogen-xhigh"},
		"gemini-2.5-pro-high":     {"gemini-2.5-pro-low"},
		"gemini-4-hydrogen-sonar": nil,
		"gemini-3-flash":          nil,
		"gemini-9-low":            nil,
	} {
		if got := a.Siblings(model); !slices.Equal(got, want) {
			t.Errorf("%s 的其它档位应为 %v，实际 %v", model, want, got)
		}
	}
}
