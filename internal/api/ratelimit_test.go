package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/liangbinchen2013/fast-oj/internal/store"
)

// 动态限流。真实请求都从 127.0.0.1 进来，而环回不参与限流（同机反向代理的原因），
// 所以这些用例走 harness.from 指定来源地址，和 IP 封禁的测试是同一个办法。

// fastMarks 把标记限速开成"不拖慢测试"的速度；产品口径 1 KB/s 由 TestPacedWriter 单独测。
func (h *harness) fastMarks() {
	h.t.Helper()
	h.app.markedRate, h.app.markedBurst = 1<<20, 1<<20
}

func (h *harness) setRateLimit(cfg store.RateLimitConfig) {
	h.t.Helper()
	if err := h.db.SetRateLimit(ctx(), 0, cfg); err != nil {
		h.t.Fatal(err)
	}
	h.app.limiter.invalidateSettings()
}

func TestRateLimitMarksAnAddressThatBustsAQuota(t *testing.T) {
	h := newHarness(t)
	h.fastMarks()
	// 用分钟桶做触发：秒桶窗口只有 1 秒，四次请求跨秒会让用例自己不稳。
	h.setRateLimit(store.RateLimitConfig{Enabled: true, PerMinute: 3})

	const ip = "203.0.113.40"
	for i := 0; i < 3; i++ {
		code, body := h.from(http.MethodGet, "/rank", ip+":1", "")
		if code != http.StatusOK || strings.Contains(body, "被标记") {
			t.Fatalf("第 %d 次访问 = %d，还不该被标记：\n%s", i+1, code, short(body))
		}
	}
	// 第 4 次撞破 1 分钟桶：这一次起就被限速，页面带产品口径的提示。
	code, body := h.from(http.MethodGet, "/rank", ip+":1", "")
	if code != http.StatusOK {
		t.Fatalf("触发标记的请求 = %d，want 200", code)
	}
	if !strings.Contains(body, "这个 IP 被标记，如果你是机房用户或重度用户请发工单") {
		t.Fatalf("被标记的页面没有提示：\n%s", short(body))
	}
	// 标记落库：桶是 1min，时长按 1 小时算。
	marks, err := h.db.ListIPMarks(ctx())
	if err != nil {
		t.Fatal(err)
	}
	if len(marks) != 1 || marks[0].IP != ip || marks[0].Bucket != rateBucketMinute {
		t.Fatalf("标记 = %+v, want 一条 %s", marks, ip)
	}
	if got := marks[0].Until - marks[0].MarkedAt; got != time.Hour.Milliseconds() {
		t.Errorf("1 分钟桶的标记时长 = %dms, want 1h", got)
	}
	if marks[0].CreatorTag != "" {
		t.Errorf("自动标记不该有署名人：%+v", marks[0])
	}

	// 邻居地址不受影响。
	if _, body := h.from(http.MethodGet, "/rank", "203.0.113.41:1", ""); strings.Contains(body, "被标记") {
		t.Error("只标记一个地址，邻居也跟着被提示")
	}

	// 已到期的标记不再生效（用一条从没积累过窗口计数的地址）。
	expired := store.IPMark{
		IP: "203.0.113.42", Bucket: rateBucketSecond,
		MarkedAt: time.Now().Add(-time.Hour).UnixMilli(),
		Until:    time.Now().Add(-time.Minute).UnixMilli(),
	}
	if err := h.db.UpsertIPMark(ctx(), expired); err != nil {
		t.Fatal(err)
	}
	h.app.marks.invalidate()
	if _, body := h.from(http.MethodGet, "/rank", "203.0.113.42:1", ""); strings.Contains(body, "被标记") {
		t.Error("已到期的标记还在限速")
	}
}

// 环回地址永远不参与限流：测试、运维 curl、同机反向代理都靠它保命。
func TestRateLimitNeverMarksLoopback(t *testing.T) {
	h := newHarness(t)
	h.setRateLimit(store.RateLimitConfig{Enabled: true, PerSecond: 1, PerMinute: 1, PerHour: 1, PerDay: 1})
	for i := 0; i < 5; i++ {
		if code, _ := h.from(http.MethodGet, "/rank", "127.0.0.1:1", ""); code != http.StatusOK {
			t.Fatalf("第 %d 次环回访问 = %d", i+1, code)
		}
	}
	if marks, err := h.db.ListIPMarks(ctx()); err != nil || len(marks) != 0 {
		t.Fatalf("环回被标记了：%+v, err=%v", marks, err)
	}
}

func TestIPRateConfigAndManualMarks(t *testing.T) {
	h := newHarness(t)
	h.fastMarks()
	keeper := h.author("rl0", permIPManage)

	code, page := h.getAs(keeper, "/admin/ips")
	if code != http.StatusOK {
		t.Fatalf("IP 管理页 = %d", code)
	}
	for _, want := range []string{"动态限流", "1 秒桶", "被标记的地址", "现在没有被标记的地址"} {
		if !strings.Contains(page, want) {
			t.Errorf("管理页缺 %q：\n%s", want, short(page))
		}
	}

	// 保存四个配额。
	code, page = h.postAs(keeper, "/admin/ips/rate", url.Values{
		"enabled": {"1"}, "per_second": {"5"}, "per_minute": {"50"},
		"per_hour": {"500"}, "per_day": {"5000"},
	})
	if !strings.Contains(page, "限流配额已保存") {
		t.Fatalf("保存配额没给出结果：\n%s", short(page))
	}
	cfg, err := h.db.RateLimit(ctx())
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.PerSecond != 5 || cfg.PerMinute != 50 || cfg.PerHour != 500 || cfg.PerDay != 5000 {
		t.Fatalf("保存后读回 %+v", cfg)
	}

	// 填错要给出可读原因，不能被静默吞掉。
	_, page = h.postAs(keeper, "/admin/ips/rate", url.Values{
		"enabled": {"1"}, "per_second": {"abc"}, "per_minute": {"50"},
		"per_hour": {"500"}, "per_day": {"5000"},
	})
	if !strings.Contains(page, "要填 0 到") {
		t.Errorf("非法配额没被拦下：\n%s", short(page))
	}
	if cfg, _ := h.db.RateLimit(ctx()); cfg.PerSecond != 5 {
		t.Errorf("非法表单把已保存的配额改坏了：%+v", cfg)
	}

	// 手动标记：页面、提示、列表、解除整条链路。
	code, page = h.postAs(keeper, "/admin/ips/marks", url.Values{
		"ip": {"203.0.113.90"}, "bucket": {"1h"}, "note": {"机房出口"},
	})
	if !strings.Contains(page, "已标记 203.0.113.90") {
		t.Fatalf("手动标记没给出结果：\n%s", short(page))
	}
	code, body := h.from(http.MethodGet, "/rank", "203.0.113.90:1", "")
	if code != http.StatusOK || !strings.Contains(body, "这个 IP 被标记，如果你是机房用户或重度用户请发工单") {
		t.Fatalf("被手动标记的地址没有提示：%d\n%s", code, short(body))
	}
	_, page = h.getAs(keeper, "/admin/ips")
	for _, want := range []string{"203.0.113.90", "机房出口", "rl0", "1 小时"} {
		if !strings.Contains(page, want) {
			t.Errorf("标记列表缺 %q：\n%s", want, short(page))
		}
	}

	// 解除之后立刻恢复。
	code, page = h.postAs(keeper, "/admin/ips/marks/203.0.113.90/remove", url.Values{})
	if !strings.Contains(page, "已解除") {
		t.Fatalf("解除标记没给出结果：\n%s", short(page))
	}
	if _, body := h.from(http.MethodGet, "/rank", "203.0.113.90:1", ""); strings.Contains(body, "被标记") {
		t.Error("解除之后仍然被限速")
	}

	// 环回、网段、乱写一律拒绝。
	for _, c := range []struct{ ip, want string }{
		{"127.0.0.1", "环回"},
		{"203.0.113.0/24", "不是单个 IP"},
		{"not-an-ip", "不是单个 IP"},
	} {
		_, page := h.postAs(keeper, "/admin/ips/marks", url.Values{"ip": {c.ip}, "bucket": {"1s"}})
		if !strings.Contains(page, c.want) {
			t.Errorf("标记 %q 没被拦住：\n%s", c.ip, short(page))
		}
	}

	// 权限：没有 ip.manage 的人看不到、也改不了。
	plain := h.author("rl1")
	if code, _ := h.getAs(plain, "/admin/ips"); code != http.StatusForbidden {
		t.Errorf("普通人进 IP 页 = %d", code)
	}
	if _, page := h.postAs(plain, "/admin/ips/rate", url.Values{
		"enabled": {"1"}, "per_second": {"1"}, "per_minute": {"1"}, "per_hour": {"1"}, "per_day": {"1"},
	}); strings.Contains(page, "限流配额已保存") {
		t.Error("普通人改动了限流配额")
	}
}

// 标记期间同时只允许一个请求：第二个请求立刻 429，槽位释放后恢复。
func TestMarkedIPAllowsOneRequestAtATime(t *testing.T) {
	h := newHarness(t)
	h.fastMarks()
	now := time.Now()
	mark := store.IPMark{
		IP: "203.0.113.60", Bucket: rateBucketSecond,
		MarkedAt: now.UnixMilli(), Until: now.Add(10 * time.Minute).UnixMilli(),
	}
	if err := h.db.UpsertIPMark(ctx(), mark); err != nil {
		t.Fatal(err)
	}
	h.app.marks.invalidate()

	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	// 直接套 guardIP：真处理器的响应都太快，测不出"同时"。
	blocking := h.app.guardIP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-gate
		_, _ = w.Write([]byte("ok"))
	}))

	do := func(ip string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = ip + ":1234"
		rec := httptest.NewRecorder()
		blocking.ServeHTTP(rec, req)
		return rec
	}

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { firstDone <- do("203.0.113.60") }()
	<-entered

	second := do("203.0.113.60")
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("同时的第二个请求 = %d, want 429", second.Code)
	}
	if second.Header().Get("Retry-After") != "1" {
		t.Errorf("429 没带 Retry-After")
	}
	if !strings.Contains(second.Body.String(), "同时只允许 1 个请求") {
		t.Errorf("429 页面没说清原因：\n%s", short(second.Body.String()))
	}

	close(gate)
	first := <-firstDone
	if first.Code != http.StatusOK || first.Body.String() != "ok" {
		t.Fatalf("第一个请求 = %d %q", first.Code, first.Body.String())
	}
	if third := do("203.0.113.60"); third.Code != http.StatusOK {
		t.Errorf("槽位释放后仍被拒 = %d", third.Code)
	}
}

// 解除标记必须连窗口账本一起清：否则同一分钟里的下一次访问当场又被标上，
// "解除"按钮看起来就像坏了。
func TestUnmarkForgivesTheWindows(t *testing.T) {
	h := newHarness(t)
	h.fastMarks()
	h.setRateLimit(store.RateLimitConfig{Enabled: true, PerMinute: 3})
	keeper := h.author("rl2", permIPManage)

	const ip = "203.0.113.50"
	for i := 0; i < 4; i++ {
		h.from(http.MethodGet, "/rank", ip+":1", "")
	}
	if marks, err := h.db.ListIPMarks(ctx()); err != nil || len(marks) != 1 {
		t.Fatalf("撞破配额后标记 = %+v, err=%v", marks, err)
	}
	if _, page := h.postAs(keeper, "/admin/ips/marks/"+ip+"/remove", url.Values{}); !strings.Contains(page, "已解除") {
		t.Fatalf("解除标记失败：\n%s", short(page))
	}
	if code, body := h.from(http.MethodGet, "/rank", ip+":1", ""); code != http.StatusOK || strings.Contains(body, "被标记") {
		t.Fatalf("解除后同一分钟内又被标上：%d\n%s", code, short(body))
	}
}

// 1 KB/s 口径本身：初始 1 KB 突发之外，字节按速率匀速放行。
func TestPacedWriterSpreadsBytes(t *testing.T) {
	rec := httptest.NewRecorder()
	w := newPacedWriter(rec, 4096, 1024) // 4 KB/s，突发 1 KB：余下 4 KB 应当约 1 秒
	body := bytes.Repeat([]byte("x"), 5120)

	start := time.Now()
	n, err := w.Write(body)
	elapsed := time.Since(start)
	if err != nil || n != len(body) {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if rec.Body.Len() != len(body) {
		t.Fatalf("写出去 %d 字节，want %d", rec.Body.Len(), len(body))
	}
	if elapsed < 900*time.Millisecond {
		t.Fatalf("5120 字节只用了 %v：4 KB/s 的闸门没生效", elapsed)
	}
}

func TestRateLimiterHitReportsTheSeverestBucket(t *testing.T) {
	var l rateLimiter
	cfg := store.RateLimitConfig{Enabled: true, PerSecond: 1, PerMinute: 2}
	t0 := time.Unix(1_700_000_000, 0)
	const ip = "203.0.113.5"

	if _, hit := l.hit(ip, t0, cfg); hit {
		t.Fatal("第一次访问就撞破了配额")
	}
	if b, hit := l.hit(ip, t0.Add(100*time.Millisecond), cfg); !hit || b != rateBucketSecond {
		t.Fatalf("第 2 次 = %q/%v, want 1s 桶", b, hit)
	}
	// 秒窗口 3 > 1，分钟窗口 3 > 2：按更严重的分钟桶算。
	if b, hit := l.hit(ip, t0.Add(200*time.Millisecond), cfg); !hit || b != rateBucketMinute {
		t.Fatalf("第 3 次 = %q/%v, want 1min 桶", b, hit)
	}
	// 秒窗口已过、分钟窗口还在：仍按分钟桶算。
	if b, hit := l.hit(ip, t0.Add(1500*time.Millisecond), cfg); !hit || b != rateBucketMinute {
		t.Fatalf("1.5 秒后 = %q/%v, want 1min 桶", b, hit)
	}
	// 分钟窗口也过了：账本归零，重新开始。
	if _, hit := l.hit(ip, t0.Add(2*time.Minute), cfg); hit {
		t.Fatal("两个窗口都过期之后还在撞配额")
	}
}

func TestMarkDurationsFollowTheBucket(t *testing.T) {
	for _, c := range []struct {
		bucket string
		want   time.Duration
	}{
		{rateBucketSecond, 10 * time.Minute},
		{rateBucketMinute, time.Hour},
		{rateBucketHour, 24 * time.Hour},
		{rateBucketDay, 72 * time.Hour},
	} {
		if got := markDuration(c.bucket); got != c.want {
			t.Errorf("markDuration(%q) = %v, want %v", c.bucket, got, c.want)
		}
	}
	if got := bucketLabel(rateBucketDay); got != "1 天" {
		t.Errorf("bucketLabel(1day) = %q", got)
	}
}
