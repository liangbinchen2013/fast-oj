package api

import (
	"context"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/liangbinchen2013/fast-oj/internal/store"
)

// 动态限流。四个固定窗口（1s / 1min / 1h / 1day）挡的是四种不同的事：瞬时爆发、
// 脚本循环、长时间抓取、整天刷站。撞破哪个桶，标记就按那个桶的口径走：
//
//	1s   → 10 分钟
//	1min → 1 小时
//	1h   → 1 天
//	1day → 3 天
//
// 标记期间这个地址被压到 1 KB/s、同时只允许 1 个请求（见 guardRate），页面顶部带着
// "请发工单"的提示；标记本身在 ip_marks 表里，活得过重启。
//
// 计数在内存里，和流量表同一条理由：每个请求写一次库会把热路径拖垮。进程重启后窗口
// 归零可以接受——已经落库的标记不会因为重启而消失。

const (
	rateBucketSecond = "1s"
	rateBucketMinute = "1min"
	rateBucketHour   = "1h"
	rateBucketDay    = "1day"

	// 标记期间的两个上限。1 KB/s、同时 1 个请求是产品口径，收在这里当默认值；
	// 测试通过 Server.markedRate / markedBurst 放开，免得每个限流用例都要真等十几秒。
	defaultMarkedRate  = 1024
	defaultMarkedBurst = 1024

	// 配额配置的缓存时长。管理员保存后本进程立刻失效，这个值只兜"别的入口改了库"；
	// 2 秒和封禁缓存的陈旧上限一致。
	rateConfigTTL = 2 * time.Second
)

// rateBucket 是四个桶的展示顺序与标签：管理页表单、标记列表、说明文字共用一份，
// 免得"1 秒"在三个地方写成三种样子。
type rateBucket struct {
	Key   string // 存进 ip_marks 的桶名
	Label string // 桶的名字
	Mark  string // 撞破它之后标记多久
}

var rateBuckets = []rateBucket{
	{rateBucketSecond, "1 秒", "10 分钟"},
	{rateBucketMinute, "1 分钟", "1 小时"},
	{rateBucketHour, "1 小时", "1 天"},
	{rateBucketDay, "1 天", "3 天"},
}

// markDurations 是"撞破这个桶，标记多久"的唯一出处。
var markDurations = map[string]time.Duration{
	rateBucketSecond: 10 * time.Minute,
	rateBucketMinute: time.Hour,
	rateBucketHour:   24 * time.Hour,
	rateBucketDay:    72 * time.Hour,
}

func markDuration(bucket string) time.Duration {
	if d, ok := markDurations[bucket]; ok {
		return d
	}
	return 10 * time.Minute
}

func bucketLabel(bucket string) string {
	for _, b := range rateBuckets {
		if b.Key == bucket {
			return b.Label
		}
	}
	return bucket
}

// clockMS 把毫秒时间戳写成人读的时刻。标记的解除时间在将来，用"什么时候"而不是
// "多久以前"。服务端本地时区，和页面上别的时间写法一致。
func clockMS(ms int64) string { return time.UnixMilli(ms).Format("2006-01-02 15:04") }

// --- 四个窗口的计数（内存） ---

type rateWindow struct {
	secondStart, minuteStart, hourStart, dayStart time.Time
	second, minute, hour, day                     int
}

type rateLimiter struct {
	mu      sync.Mutex
	windows map[string]*rateWindow
	full    bool
	// busy 是"标记地址同时只许 1 个请求"的那把锁：key 存在 = 已有一个请求在手上。
	busy map[string]bool

	cfg       store.RateLimitConfig
	cfgAt     time.Time
	cfgLoaded bool
}

// hit 记一次访问，并回答"这次访问把哪个桶撞破了"。桶按严重程度从长到短检查：
// 撞破一天桶的地址必然也撞破了更短的桶，按 3 天标记才是该有的后果。
//
// 窗口是固定窗口，不是滑动窗口：起点加上窗口长度就归零。这样每个地址只占四个整数，
// 5000 个地址的账在内存里也很轻。
func (l *rateLimiter) hit(ip string, now time.Time, cfg store.RateLimitConfig) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.windows == nil {
		l.windows = map[string]*rateWindow{}
	}
	w := l.windows[ip]
	if w == nil {
		// 和流量表同一个上限：换地址刷的机器人不该把内存撑爆，代价是新地址不再记账。
		if len(l.windows) >= maxTrackedIPs {
			l.full = true
			return "", false
		}
		w = &rateWindow{}
		l.windows[ip] = w
	}
	reset := func(start *time.Time, count *int, span time.Duration) {
		if now.Sub(*start) >= span {
			*start, *count = now, 0
		}
		*count++
	}
	reset(&w.secondStart, &w.second, time.Second)
	reset(&w.minuteStart, &w.minute, time.Minute)
	reset(&w.hourStart, &w.hour, time.Hour)
	reset(&w.dayStart, &w.day, 24*time.Hour)
	switch {
	case cfg.PerDay > 0 && w.day > cfg.PerDay:
		return rateBucketDay, true
	case cfg.PerHour > 0 && w.hour > cfg.PerHour:
		return rateBucketHour, true
	case cfg.PerMinute > 0 && w.minute > cfg.PerMinute:
		return rateBucketMinute, true
	case cfg.PerSecond > 0 && w.second > cfg.PerSecond:
		return rateBucketSecond, true
	}
	return "", false
}

// settings 是配额的热路径入口：请求路径不能每跳查一次库，所以缓存 2 秒；
// 本进程保存设置时立刻失效。
func (l *rateLimiter) settings(ctx context.Context, db *store.DB) store.RateLimitConfig {
	l.mu.Lock()
	if l.cfgLoaded && time.Since(l.cfgAt) < rateConfigTTL {
		cfg := l.cfg
		l.mu.Unlock()
		return cfg
	}
	l.mu.Unlock()

	cfg, err := db.RateLimit(ctx)
	if err != nil {
		// 数据库打嗝时沿用上一份已知配置；从没读到过就按默认口径（默认配额很宽，
		// 不会误伤正常访客）。错误不在这里刷日志：settings 每 2 秒最多探一次。
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.cfgLoaded {
			return l.cfg
		}
		return store.DefaultRateLimit()
	}
	l.mu.Lock()
	l.cfg, l.cfgAt, l.cfgLoaded = cfg, time.Now(), true
	l.mu.Unlock()
	return cfg
}

func (l *rateLimiter) invalidateSettings() {
	l.mu.Lock()
	l.cfgLoaded = false
	l.mu.Unlock()
}

// saturated reports whether the window table hit its cap, so the admin page can say
// that new addresses are no longer being counted instead of quietly looking clean.
func (l *rateLimiter) saturated() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.full
}

// forgive 清掉一个地址的窗口账本。管理员解除标记时调用：不这么做的话，同一分钟里
// 下一次访问立刻又超过配额、当场重新标上，"解除"按钮看起来就像坏了。
func (l *rateLimiter) forgive(ip string) {
	l.mu.Lock()
	delete(l.windows, ip)
	l.mu.Unlock()
}

// enter 占住这个地址唯一的并发槽。false 表示手上已经有一个请求了。
func (l *rateLimiter) enter(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busy == nil {
		l.busy = map[string]bool{}
	}
	if l.busy[ip] {
		return false
	}
	l.busy[ip] = true
	return true
}

func (l *rateLimiter) leave(ip string) {
	l.mu.Lock()
	delete(l.busy, ip)
	l.mu.Unlock()
}

// --- 标记（落库 + 缓存） ---

// markCache 让请求路径不必每跳查一次库，做法和 banCache 一样。新标记来自本进程，
// 写完立刻失效，所以它一定在下一个请求就生效；2 秒只是别的进程改库时的陈旧上限。
type markCache struct {
	mu     sync.RWMutex
	marks  map[string]store.IPMark
	loaded time.Time
}

func (c *markCache) current(db *store.DB) map[string]store.IPMark {
	c.mu.RLock()
	fresh := time.Since(c.loaded) < rateConfigTTL
	marks := c.marks
	c.mu.RUnlock()
	if fresh {
		return marks
	}
	list, err := db.ListIPMarks(context.Background())
	if err != nil {
		// 和封禁缓存同一条：数据库打嗝时保留上一份已知名单，别让限速悄悄消失。
		return marks
	}
	next := make(map[string]store.IPMark, len(list))
	for _, m := range list {
		next[m.IP] = m
	}
	c.mu.Lock()
	c.marks, c.loaded = next, time.Now()
	c.mu.Unlock()
	return next
}

func (c *markCache) invalidate() {
	c.mu.Lock()
	c.marks, c.loaded = nil, time.Time{}
	c.mu.Unlock()
}

// --- 请求路径 ---

// ipMarkKey 存"这次请求来自一个被标记的地址"这个事实，页面渲染（page()）据此
// 在正文上方显示提示，连 429 错误页也带着它。
type ipMarkKey struct{}

func markFromContext(ctx context.Context) (store.IPMark, bool) {
	m, ok := ctx.Value(ipMarkKey{}).(store.IPMark)
	return m, ok
}

// markNotice 是页面上那条提示。产品口径的句子原样保留，后面补上解除时间：
// 访客知道要等多久，工单里也方便写这个时间。
func markNotice(r *http.Request) string {
	m, ok := markFromContext(r.Context())
	if !ok {
		return ""
	}
	return "这个 IP 被标记，如果你是机房用户或重度用户请发工单。" +
		"本机访问已限速到 1 KB/s、同时只允许 1 个请求；标记将在 " + clockMS(m.Until) + " 自动解除。"
}

// guardRate 是 guardIP 里限流的那一半：名单里的地址直接限速；名单外的先记账，
// 撞破配额就当场标记（这次请求也一起限速）。环回地址在调用方就被跳过了。
func (s *Server) guardRate(w http.ResponseWriter, r *http.Request, addr netip.Addr, next http.Handler) {
	now := time.Now()
	ip := addr.String()
	if m, ok := s.marks.current(s.db)[ip]; ok && m.Active(now) {
		s.serveMarked(w, r, m, next)
		return
	}
	cfg := s.limiter.settings(r.Context(), s.db)
	if !cfg.Enabled {
		next.ServeHTTP(w, r)
		return
	}
	bucket, exceeded := s.limiter.hit(ip, now, cfg)
	if !exceeded {
		next.ServeHTTP(w, r)
		return
	}
	m := store.IPMark{
		IP:       ip,
		Bucket:   bucket,
		MarkedAt: now.UnixMilli(),
		Until:    now.Add(markDuration(bucket)).UnixMilli(),
		Note:     "自动标记：触到 " + bucket + " 桶",
	}
	if err := s.db.UpsertIPMark(r.Context(), m); err != nil {
		// 记不下这笔账就别假装在限速：放行这一跳，等下一次访问重试。
		s.log.Error("mark ip", "ip", ip, "err", err)
		next.ServeHTTP(w, r)
		return
	}
	s.marks.invalidate()
	s.log.Warn("ip marked", "ip", ip, "bucket", bucket, "until", clockMS(m.Until))
	s.serveMarked(w, r, m, next)
}

// serveMarked 兑现"1 KB/s + 同时 1 个请求"：拿到并发槽的请求照常走，响应字节被
// pacedWriter 压住；拿不到槽的立刻 429，并附上 Retry-After。
func (s *Server) serveMarked(w http.ResponseWriter, r *http.Request, m store.IPMark, next http.Handler) {
	r = r.WithContext(context.WithValue(r.Context(), ipMarkKey{}, m))
	if !s.limiter.enter(m.IP) {
		w.Header().Set("Retry-After", "1")
		s.respondError(w, r, http.StatusTooManyRequests,
			"这个地址正在限速：同时只允许 1 个请求，请等上一个请求结束再点。")
		return
	}
	defer s.limiter.leave(m.IP)
	next.ServeHTTP(newPacedWriter(w, s.markedRate, s.markedBurst), r)
}

// pacedWriter 是标记地址的带宽闸门：令牌桶，初始 burst 字节立即通过，之后按
// rate 字节/秒匀速放行。写多少睡多少由这里统一算，处理器不用知道限速的存在。
//
// 它只压响应体：请求体（提交的源码）本来就只有几十 KB，而且限速的目的是让
// 刷站的机器慢下来，不是让一次提交传到一半。
type pacedWriter struct {
	http.ResponseWriter
	rate, burst float64
	tokens      float64
	last        time.Time
}

func newPacedWriter(w http.ResponseWriter, rate, burst float64) *pacedWriter {
	return &pacedWriter{ResponseWriter: w, rate: rate, burst: burst, tokens: burst, last: time.Now()}
}

func (p *pacedWriter) Write(b []byte) (int, error) {
	written := 0
	for len(b) > 0 {
		n := len(b)
		if n > 1024 {
			n = 1024
		}
		p.spend(float64(n))
		k, err := p.ResponseWriter.Write(b[:n])
		written += k
		if err != nil {
			return written, err
		}
		b = b[n:]
	}
	return written, nil
}

func (p *pacedWriter) spend(n float64) {
	for {
		now := time.Now()
		p.tokens += now.Sub(p.last).Seconds() * p.rate
		if p.tokens > p.burst {
			p.tokens = p.burst
		}
		p.last = now
		if p.tokens >= n {
			p.tokens -= n
			return
		}
		need := (n - p.tokens) / p.rate
		time.Sleep(time.Duration(need * float64(time.Second)))
	}
}
