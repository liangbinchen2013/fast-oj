package store

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// 动态限流的两半：配额（四个固定窗口各允许多少次）和标记（谁被压到 1 KB/s、到什么时候）。
// 配额和站点设置一样存在 site_settings 里，随管理员表单一起改；标记单独一张 ip_marks 表，
// 因为它要跨重启存活，而且每一条记录都是"已经发生的事"，不是一个可以随手重写的参数。

// MaxRateQuota 是管理员能填的配额上限。它只需要大到不会误伤，不需要精确：
// 一天一百万次已经远超任何正常访客，再大就该关掉这一档，而不是继续加。
const MaxRateQuota = 1_000_000

// RateLimitConfig 是四个桶各自的允许次数。0 表示这一档不限——管理员可以把某个
// 窗口单独关掉，而不是被逼着填一个假的大数。
type RateLimitConfig struct {
	Enabled   bool
	PerSecond int
	PerMinute int
	PerHour   int
	PerDay    int
}

// DefaultRateLimit 是没进过设置页的站点用的口径：宽到正常浏览（包括十几个人共用
// 一个出口的机房 NAT）不会碰到，但按秒刷、按分钟抓、整天爬的脚本都会撞上。
func DefaultRateLimit() RateLimitConfig {
	return RateLimitConfig{Enabled: true, PerSecond: 100, PerMinute: 1800, PerHour: 30000, PerDay: 120000}
}

// Normalized 把表单里读出来的数按同一套规则收敛：负数或超上限落回默认值。
// 0 是合法值（这一档不限），缺行也走默认值——和积分参数的兜底是同一个思路。
func (c RateLimitConfig) Normalized() RateLimitConfig {
	d := DefaultRateLimit()
	clamp := func(v, fallback int) int {
		if v < 0 || v > MaxRateQuota {
			return fallback
		}
		return v
	}
	c.PerSecond = clamp(c.PerSecond, d.PerSecond)
	c.PerMinute = clamp(c.PerMinute, d.PerMinute)
	c.PerHour = clamp(c.PerHour, d.PerHour)
	c.PerDay = clamp(c.PerDay, d.PerDay)
	return c
}

// RateLimit 读四个配额与开关。缺行、写坏一律落默认值：一份读不出来的设置不能让
// 管理页打不开。缺行和显式 0 的区别要保住：缺行 = 默认配额，0 = 这一档不限。
func (db *DB) RateLimit(ctx context.Context) (RateLimitConfig, error) {
	rows, err := db.SQL.QueryContext(ctx,
		`SELECT key, value FROM site_settings WHERE key LIKE 'ratelimit.%'`)
	if err != nil {
		return RateLimitConfig{}, err
	}
	defer rows.Close()
	values := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return RateLimitConfig{}, err
		}
		values[k] = v
	}
	if err := rows.Err(); err != nil {
		return RateLimitConfig{}, err
	}
	d := DefaultRateLimit()
	cfg := RateLimitConfig{
		Enabled:   true,
		PerSecond: d.PerSecond,
		PerMinute: d.PerMinute,
		PerHour:   d.PerHour,
		PerDay:    d.PerDay,
	}
	if v, ok := values[setRateEnabled]; ok {
		cfg.Enabled = v != "0"
	}
	quota := func(key string, dst *int) {
		raw, ok := values[key]
		if !ok {
			return
		}
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || n < 0 || n > MaxRateQuota {
			return
		}
		*dst = n
	}
	quota(setRateSecond, &cfg.PerSecond)
	quota(setRateMinute, &cfg.PerMinute)
	quota(setRateHour, &cfg.PerHour)
	quota(setRateDay, &cfg.PerDay)
	return cfg, nil
}

// SetRateLimit 一次写全五项：半套配额比一套旧的更难看，保存一次就该全部生效。
func (db *DB) SetRateLimit(ctx context.Context, byUserID int64, cfg RateLimitConfig) error {
	cfg = cfg.Normalized()
	return db.setMany(ctx, byUserID, []settingWrite{
		{setRateEnabled, boolSwitch(cfg.Enabled)},
		{setRateSecond, strconv.Itoa(cfg.PerSecond)},
		{setRateMinute, strconv.Itoa(cfg.PerMinute)},
		{setRateHour, strconv.Itoa(cfg.PerHour)},
		{setRateDay, strconv.Itoa(cfg.PerDay)},
	})
}

// IPMark 是一条"这个地址现在被限速"的记录。Bucket 是触发它的桶名（1s / 1min / 1h /
// 1day）：自动标记记下撞破的那个桶，手动标记让管理员选一个，时长按同一个换算表走。
type IPMark struct {
	IP         string
	Bucket     string
	MarkedAt   int64
	Until      int64
	Note       string
	CreatedBy  int64
	CreatorTag string
}

// Active 判断标记是否还在生效。到期记录先留着，由列表页顺手清理；判断本身不依赖库。
func (m IPMark) Active(now time.Time) bool { return m.Until > now.UnixMilli() }

var (
	// ErrNotMarkAddress refuses CIDR blocks: a mark means "this address is slow",
	// 而把一整段压成 1 KB/s 会连无辜的邻居一起罚——那应该用封禁或调配额，不是标记。
	ErrNotMarkAddress = errors.New("要写成单个 IP 地址，例如 203.0.113.9（标记不支持网段）")
	// ErrMarkLoopback refuses 127.0.0.1 / ::1: 环回就是这台机器自己（同机反向代理时
	// 甚至是所有访客），标记它等于把整站压成 1 KB/s，连管理员来这一页解除标记都慢。
	ErrMarkLoopback = errors.New("不能标记环回地址（127.0.0.1 / ::1）：那等于把整站限速")
)

// NormalizeMarkIP 校验手动标记的输入：只收单个地址，写法规范成 v4/v6 本来的样子。
func NormalizeMarkIP(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.ContainsRune(raw, '/') {
		return "", ErrNotMarkAddress
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return "", ErrNotMarkAddress
	}
	addr = addr.Unmap()
	if addr.IsLoopback() {
		return "", ErrMarkLoopback
	}
	// 带 zone 的链路本地地址（fe80::1%eth0）永远不会出现在 RemoteAddr 的匹配里
	// （那边会把 zone 剥掉），存进来只会是一条谁都匹配不上的死记录。
	if addr.Zone() != "" {
		return "", ErrNotMarkAddress
	}
	return addr.String(), nil
}

// UpsertIPMark 写入或刷新一条标记。重复标记同一地址就是改它的桶、原因和解除时间，
// 因为管理员的意图是"让它继续慢着"，而不是留下两条互相矛盾的记录。
func (db *DB) UpsertIPMark(ctx context.Context, m IPMark) error {
	note := strings.TrimSpace(m.Note)
	if len(note) > 200 {
		note = note[:200]
	}
	_, err := db.SQL.ExecContext(ctx,
		`INSERT INTO ip_marks (ip, bucket, marked_at, until, note, created_by)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(ip) DO UPDATE SET bucket=excluded.bucket, marked_at=excluded.marked_at,
		                                   until=excluded.until, note=excluded.note,
		                                   created_by=excluded.created_by`,
		m.IP, m.Bucket, m.MarkedAt, m.Until, note, nullInt64(m.CreatedBy))
	return err
}

const markColumns = `m.ip, m.bucket, m.marked_at, m.until, m.note, IFNULL(m.created_by, 0), IFNULL(u.handle, '')`

func scanMark(row scanner) (IPMark, error) {
	var m IPMark
	if err := row.Scan(&m.IP, &m.Bucket, &m.MarkedAt, &m.Until, &m.Note, &m.CreatedBy, &m.CreatorTag); err != nil {
		return m, notFound(err)
	}
	return m, nil
}

// ListIPMarks 按标记时间从新到旧：刚发生的事排最上面。
func (db *DB) ListIPMarks(ctx context.Context) ([]IPMark, error) {
	rows, err := db.SQL.QueryContext(ctx, `SELECT `+markColumns+`
		 FROM ip_marks m LEFT JOIN users u ON u.id=m.created_by
		 ORDER BY m.marked_at DESC, m.ip`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []IPMark
	for rows.Next() {
		m, err := scanMark(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteIPMark reports whether a row was actually removed.
func (db *DB) DeleteIPMark(ctx context.Context, ip string) (bool, error) {
	res, err := db.SQL.ExecContext(ctx, `DELETE FROM ip_marks WHERE ip=?`, strings.TrimSpace(ip))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// PruneIPMarks 删掉已经到期的标记。列表页每次打开顺手做一次：这张表只会保留正在
// 生效和刚到期的一小撮记录，不值得为它单开一个清理协程。
func (db *DB) PruneIPMarks(ctx context.Context, now time.Time) error {
	_, err := db.SQL.ExecContext(ctx, `DELETE FROM ip_marks WHERE until <= ?`, now.UnixMilli())
	return err
}
