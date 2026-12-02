package antigravity

import (
	"encoding/json"
	"testing"
)

// AI 积分在付费档位的 availableCredits 里：int64 可能写成字符串，值为 0 时 proto3 省略 creditAmount；
// 没有付费档位或没给积分时为 nil。
func TestSubscriptionCredits(t *testing.T) {
	for _, tc := range []struct {
		body string
		want *float64
	}{
		{`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"1200"}]}}`, ptr(1200)},
		{`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":35.5}]}}`, ptr(35.5)},
		{`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI"}]}}`, ptr(0)},
		{`{"paidTier":{"id":"g1-pro-tier"}}`, nil},
		{`{"currentTier":{"id":"free-tier"}}`, nil},
	} {
		var r loadCodeAssistResponse
		if err := json.Unmarshal([]byte(tc.body), &r); err != nil {
			t.Fatal(err)
		}
		got := r.subscription().Credits
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: credits = %v, want %v", tc.body, deref(got), deref(tc.want))
		}
	}
}

func ptr(f float64) *float64 { return &f }

func deref(f *float64) any {
	if f == nil {
		return nil
	}
	return *f
}

// 套餐档次：Starter（免费账号和降档的）、没有付费档的免费档都是 free；Ultra、Pro 按付费档位；没查过或认不出为空。
func TestSubscriptionTier(t *testing.T) {
	for _, tc := range []struct {
		s    Subscription
		want string
	}{
		{Subscription{PaidTier: "Antigravity Starter Quota", PaidTierID: "free-tier", CurrentTierID: "free-tier"}, TierFree},
		{Subscription{CurrentTier: "Antigravity", CurrentTierID: "free-tier"}, TierFree},
		{Subscription{PaidTier: "Google AI Pro", PaidTierID: "g1-pro-tier", CurrentTierID: "free-tier"}, TierPro},
		{Subscription{PaidTier: "Google AI Ultra", PaidTierID: "g1-ultra-tier"}, TierUltra},
		{Subscription{PaidTier: "Antigravity Starter Quota", DowngradedFrom: "Google AI Pro"}, TierFree},
		{Subscription{}, ""},
		{Subscription{PaidTier: "Something Else", PaidTierID: "x-tier"}, ""},
	} {
		if got := tc.s.Tier(); got != tc.want {
			t.Errorf("%+v: Tier = %q, want %q", tc.s, got, tc.want)
		}
	}
}

// 降档只认"之前是付费档、现在是 Starter"：一直是 Starter 的免费账号不算；降档后再查到 Starter 沿用降档前的档位；
// 恢复成付费档时清掉。
func TestCarrySubscription(t *testing.T) {
	pro := Subscription{PaidTier: "Google AI Pro", PaidTierID: "g1-pro-tier"}
	starter := Subscription{PaidTier: "Antigravity Starter Quota", PaidTierID: "free-tier"}
	if s := CarrySubscription(Subscription{}, starter); s.Downgraded() || s.Tier() != TierFree {
		t.Fatalf("新导入的免费账号不应算降档：%+v", s)
	}
	if s := CarrySubscription(starter, starter); s.Downgraded() {
		t.Fatalf("一直是 Starter 不应算降档：%+v", s)
	}
	down := CarrySubscription(pro, starter)
	if !down.Downgraded() || down.DowngradedFrom != "Google AI Pro" {
		t.Fatalf("Pro 降到 Starter 应记下原档位：%+v", down)
	}
	if s := CarrySubscription(down, starter); !s.Downgraded() || s.DowngradedFrom != "Google AI Pro" {
		t.Fatalf("降档后再查到 Starter 应沿用：%+v", s)
	}
	if s := CarrySubscription(down, pro); s.Downgraded() || s.DowngradedFrom != "" {
		t.Fatalf("恢复付费档应清掉降档：%+v", s)
	}
}
