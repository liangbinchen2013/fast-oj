package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRateLimitDefaultsAndRoundTrip(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// 没进过设置页的站点：默认开启，四个桶都是默认配额。
	cfg, err := db.RateLimit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg != DefaultRateLimit() {
		t.Fatalf("默认配置 = %+v, want %+v", cfg, DefaultRateLimit())
	}

	// 显式 0 表示"这一档不限"，和缺行（= 默认配额）必须能区分开。
	saved := RateLimitConfig{Enabled: false, PerSecond: 0, PerMinute: 7, PerHour: 0, PerDay: MaxRateQuota}
	if err := db.SetRateLimit(ctx, 0, saved); err != nil {
		t.Fatal(err)
	}
	got, err := db.RateLimit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got != saved {
		t.Fatalf("保存后读回 %+v, want %+v", got, saved)
	}

	// 越界与负数落回默认值，不把整页设置带坏。
	if err := db.SetRateLimit(ctx, 0, RateLimitConfig{
		Enabled: true, PerSecond: -5, PerMinute: MaxRateQuota + 1, PerHour: 60, PerDay: 0,
	}); err != nil {
		t.Fatal(err)
	}
	got, err = db.RateLimit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d := DefaultRateLimit()
	if got.PerSecond != d.PerSecond || got.PerMinute != d.PerMinute {
		t.Errorf("越界值没落回默认：%+v", got)
	}
	if got.PerHour != 60 || got.PerDay != 0 || !got.Enabled {
		t.Errorf("合法值被连带改坏：%+v", got)
	}
}

func TestIPMarkLifecycle(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Now()

	mark := IPMark{
		IP: "203.0.113.9", Bucket: "1s",
		MarkedAt: now.UnixMilli(), Until: now.Add(10 * time.Minute).UnixMilli(),
		Note: "自动标记：触到 1s 桶",
	}
	if err := db.UpsertIPMark(ctx, mark); err != nil {
		t.Fatal(err)
	}
	// 再标一次同一地址是刷新，不是新增一条。
	mark.Bucket, mark.Until = "1day", now.Add(72*time.Hour).UnixMilli()
	if err := db.UpsertIPMark(ctx, mark); err != nil {
		t.Fatal(err)
	}
	list, err := db.ListIPMarks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Bucket != "1day" {
		t.Fatalf("upsert 之后 = %+v, want 一条 1day", list)
	}
	if !list[0].Active(now) {
		t.Error("生效中的标记被判成过期")
	}

	// 手动标记记下是谁标的。
	u := mustUser(t, db, "alice")
	manual := IPMark{
		IP: "203.0.113.10", Bucket: "1h",
		MarkedAt: now.UnixMilli(), Until: now.Add(24 * time.Hour).UnixMilli(),
		Note: "机房出口", CreatedBy: u.ID,
	}
	if err := db.UpsertIPMark(ctx, manual); err != nil {
		t.Fatal(err)
	}
	list, err = db.ListIPMarks(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("列表 = %+v, err=%v", list, err)
	}
	if list[0].CreatorTag != "alice" || list[0].Note != "机房出口" {
		t.Errorf("手动标记的署名丢了：%+v", list[0])
	}

	// 到期记录在列表前被清掉，生效中的留着。
	expired := IPMark{
		IP: "203.0.113.11", Bucket: "1s",
		MarkedAt: now.Add(-time.Hour).UnixMilli(), Until: now.Add(-time.Minute).UnixMilli(),
	}
	if err := db.UpsertIPMark(ctx, expired); err != nil {
		t.Fatal(err)
	}
	if err := db.PruneIPMarks(ctx, now); err != nil {
		t.Fatal(err)
	}
	list, err = db.ListIPMarks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range list {
		if m.IP == "203.0.113.11" {
			t.Error("到期标记没有被清理")
		}
	}
	if len(list) != 2 {
		t.Fatalf("清理后剩 %d 条，want 2: %+v", len(list), list)
	}

	removed, err := db.DeleteIPMark(ctx, "203.0.113.9")
	if err != nil || !removed {
		t.Fatalf("删除生效标记 = %v, %v", removed, err)
	}
	if removed, _ := db.DeleteIPMark(ctx, "203.0.113.9"); removed {
		t.Error("删除两次，第二次还报成功")
	}
}

func TestNormalizeMarkIP(t *testing.T) {
	for _, c := range []struct {
		in, want string
		err      error
	}{
		{"203.0.113.9", "203.0.113.9", nil},
		{" 203.0.113.9 ", "203.0.113.9", nil},
		{"::ffff:203.0.113.9", "203.0.113.9", nil}, // v4-in-v6 存成它本来的 v4
		{"2001:db8::1", "2001:db8::1", nil},
		{"203.0.113.0/24", "", ErrNotMarkAddress}, // 标记只针对单个地址
		{"127.0.0.1", "", ErrMarkLoopback},
		{"::1", "", ErrMarkLoopback},
		{"::ffff:127.0.0.1", "", ErrMarkLoopback},
		{"fe80::1%eth0", "", ErrNotMarkAddress}, // 带 zone 的地址永远匹配不上 RemoteAddr
		{"example.com", "", ErrNotMarkAddress},
		{"", "", ErrNotMarkAddress},
	} {
		got, err := NormalizeMarkIP(c.in)
		if !errors.Is(err, c.err) {
			t.Errorf("NormalizeMarkIP(%q) err = %v, want %v", c.in, err, c.err)
			continue
		}
		if got != c.want {
			t.Errorf("NormalizeMarkIP(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
