// budget.go：项目月度预算告警（F-B-03 前半）。
//
// 预算：项目 → 月度 USD 上限（projects 表扩列 budget_usd，0=未设）；
// 每轮检测：项目本月 usage×价格（与 Charge 同口径）≥ budget → 告警（notify 外推）。
// 同一账期同项目只告警一次（budget_fired 表记 month）。
package focus

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// BudgetAlert 预算告警。
type BudgetAlert struct {
	Project     string  `json:"project"`
	Month       string  `json:"month"`
	SpentUSD    float64 `json:"spent_usd"`
	BudgetUSD   float64 `json:"budget_usd"`
	UsedPct     float64 `json:"used_pct"`
}

// EnsureBudgetSchema 预算面 schema（幂等）。
func EnsureBudgetSchema(db *sql.DB) error {
	if _, err := db.Exec(`ALTER TABLE projects ADD COLUMN budget_usd REAL NOT NULL DEFAULT 0`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		return err
	}
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS budget_fired (
		project TEXT NOT NULL, month TEXT NOT NULL, fired_at TEXT NOT NULL,
		PRIMARY KEY (project, month)
	)`)
	return err
}

// SetBudget 设项目月度预算（USD；0=清除）。
func (e *Exporter) SetBudget(project string, usd float64) error {
	r, err := e.DB.Exec(`UPDATE projects SET budget_usd=? WHERE name=?`, usd, project)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		_, err = e.DB.Exec(`INSERT INTO projects (name, budget_usd) VALUES (?,?)
			ON CONFLICT(name) DO UPDATE SET budget_usd=excluded.budget_usd`, project, usd)
	}
	return err
}

// CheckBudgets 全量预算检测：返回本轮触顶项目（同账期去重后）。
func (e *Exporter) CheckBudgets() ([]BudgetAlert, error) {
	now := e.NowFn()
	month := now.UTC().Format("2006-01")
	start := month + "-01T00:00:00Z"
	y, m := 0, 0
	if _, err := fmt.Sscanf(month, "%d-%d", &y, &m); err != nil {
		return nil, fmt.Errorf("月份解析: %w", err)
	}
	nextY, nextM := y, m+1
	if nextM > 12 {
		nextY, nextM = y+1, 1
	}
	end := fmt.Sprintf("%04d-%02d-01T00:00:00Z", nextY, nextM)

	// 项目预算 + 本月成本（usage×价格聚合，与 Charge 口径一致：nonCached×in + cached×cached + out×out）
	rows, err := e.DB.Query(`SELECT p.name, p.budget_usd,
		COALESCE(u.spent, 0) FROM projects p LEFT JOIN (
			SELECT us.project AS proj,
				SUM((us.prompt_tokens - us.cached_tokens) * COALESCE(mp.price_in, 0)
					+ us.cached_tokens * COALESCE(mp.price_cached, mp.price_in, 0)
					+ us.completion_tokens * COALESCE(mp.price_out, 0)) / 1e6 AS spent
			FROM usage us
			LEFT JOIN model_prices mp ON mp.model = us.route
			WHERE us.ts >= ? AND us.ts < ? GROUP BY us.project
		) u ON u.proj = p.name
		WHERE p.budget_usd > 0`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// 先读尽游标（rows 持有连接时 Exec 会 SQLITE_BUSY）
	type cand struct {
		project       string
		budget, spent float64
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.project, &c.budget, &c.spent); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if c.spent >= c.budget {
			cands = append(cands, c)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	var out []BudgetAlert
	for _, c := range cands {
		// 同账期去重（已告警过跳过）
		var fired int
		_ = e.DB.QueryRow(`SELECT COUNT(*) FROM budget_fired WHERE project=? AND month=?`, c.project, month).Scan(&fired)
		if fired > 0 {
			continue
		}
		if _, err := e.DB.Exec(`INSERT INTO budget_fired (project, month, fired_at) VALUES (?,?,?)`,
			c.project, month, now.UTC().Format(time.RFC3339)); err != nil {
			return nil, err
		}
		out = append(out, BudgetAlert{
			Project: c.project, Month: month, SpentUSD: c.spent, BudgetUSD: c.budget,
			UsedPct: c.spent / c.budget * 100,
		})
	}
	return out, nil
}
