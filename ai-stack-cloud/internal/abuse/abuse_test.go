package abuse

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// abuse_test.go：F-B-04 验收——注入异常用量后 ≤1 检测周期告警。

func newDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "abuse.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE usage (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
		api_key_id TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
		prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL,
		cached_tokens INTEGER NOT NULL DEFAULT 0, requests INTEGER NOT NULL DEFAULT 1,
		error_code TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		t.Fatal(err)
	}
	return db
}

func ins(t *testing.T, db *sql.DB, ts time.Time, key string, requests int, errCode string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO usage (ts, route, model, api_key_id, project, prompt_tokens, completion_tokens, cached_tokens, requests, error_code)
		VALUES (?,?,?,?,?,10,5,0,?,?)`,
		ts.UTC().Format(time.RFC3339), "r1", "m1", key, "proj", requests, errCode)
	if err != nil {
		t.Fatal(err)
	}
}

// 正常基线：10 个小时桶 × 每小时 20 请求；最后 1 小时突增 500 → usage_spike。
func TestUsageSpike(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	for h := 10; h >= 1; h-- {
		ins(t, db, now.Add(-time.Duration(h)*time.Hour).Truncate(time.Hour), "key-a", 20, "")
	}
	ins(t, db, now.Truncate(time.Hour), "key-a", 500, "")

	c := New(db)
	c.NowFn = func() time.Time { return now }
	c.ZK = 3
	findings, err := c.Check()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range findings {
		if f.Kind == "usage_spike" && f.Subject == "key-a" {
			found = true
			if f.Value != 500 {
				t.Errorf("突增值应 500: %v", f.Value)
			}
			if f.ZScore <= 3 {
				t.Errorf("z 应 >3: %v", f.ZScore)
			}
		}
	}
	if !found {
		t.Fatalf("应发现 usage_spike: %+v", findings)
	}
}

// 正常波动不误报（每小时 18-22 请求）。
func TestNoFalsePositive(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	for h := 11; h >= 0; h-- {
		v := 18 + h%5
		ins(t, db, now.Add(-time.Duration(h)*time.Hour).Truncate(time.Hour), "key-b", v, "")
	}
	c := New(db)
	c.NowFn = func() time.Time { return now }
	findings, err := c.Check()
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("正常波动不应告警: %+v", findings)
	}
}

// 错误率突增：基线全 200，最后 1 小时 60% 错误 → error_spike。
func TestErrorSpike(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	for h := 10; h >= 1; h-- {
		ins(t, db, now.Add(-time.Duration(h)*time.Hour).Truncate(time.Hour), "key-c", 100, "")
	}
	ins(t, db, now.Truncate(time.Hour), "key-c", 100, "HTTP429")

	c := New(db)
	c.NowFn = func() time.Time { return now }
	findings, err := c.Check()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range findings {
		if f.Kind == "error_spike" && f.Subject == "key-c" {
			found = true
		}
	}
	if !found {
		t.Fatalf("应发现 error_spike: %+v", findings)
	}
}

// 深夜高频：23-6 点窗口内 1h 300 请求 → offhours_burst。
func TestOffHoursBurst(t *testing.T) {
	db := newDB(t)
	// 假定当前 02:00（深夜窗口内）
	now := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
	ins(t, db, now.Add(-30*time.Minute), "key-night", 300, "")

	c := New(db)
	c.NowFn = func() time.Time { return now }
	c.OffHoursStart, c.OffHoursEnd = 23, 6
	c.OffHoursMinRequests = 200
	findings, err := c.Check()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range findings {
		if f.Kind == "offhours_burst" && f.Subject == "key-night" {
			found = true
			if !strings.Contains(f.Detail, "23-06") {
				t.Errorf("detail 应含时段: %s", f.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("应发现 offhours_burst: %+v", findings)
	}

	// 同量请求在白天 → 不告警
	day := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	c.NowFn = func() time.Time { return day }
	db2 := newDB(t)
	ins(t, db2, day.Add(-30*time.Minute), "key-night", 300, "")
	c2 := New(db2)
	c2.NowFn = func() time.Time { return day }
	c2.OffHoursStart, c2.OffHoursEnd = 23, 6
	c2.OffHoursMinRequests = 200
	findings2, _ := c2.Check()
	for _, f := range findings2 {
		if f.Kind == "offhours_burst" {
			t.Fatalf("白天不应触发深夜规则: %+v", f)
		}
	}
}

// 基线不足不判（冷启动 Key 不误报）。
func TestMinBaseline(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	// 只有 2 个桶 + 1 个突增 → 低于 MinBaseline=6 不判
	ins(t, db, now.Add(-2*time.Hour).Truncate(time.Hour), "key-new", 20, "")
	ins(t, db, now.Add(-1*time.Hour).Truncate(time.Hour), "key-new", 20, "")
	ins(t, db, now.Truncate(time.Hour), "key-new", 500, "")
	c := New(db)
	c.NowFn = func() time.Time { return now }
	findings, err := c.Check()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		if f.Subject == "key-new" && f.Kind == "usage_spike" {
			t.Fatalf("基线不足不应判: %+v", f)
		}
	}
}
