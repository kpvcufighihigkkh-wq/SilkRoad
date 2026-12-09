package retention

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"
)

// purgeInterval 是自动清理的执行间隔：每天一次足够。
const purgeInterval = 24 * time.Hour

// rule 是一张表的清理规则。按「子表在前、父表在后」排列，
// 配合 SQL 里的 NOT EXISTS 守卫，保证不会删除仍被引用的父记录。
type rule struct {
	table string
	days  int
	sql   string
}

// Manager 执行按类型的保留期清理。
type Manager struct {
	db       *sql.DB
	rules    []rule
	vacuum   bool
	interval time.Duration

	// now 可在测试中替换。
	now func() time.Time
}

// NewManager 按配置构建清理器。
//
// 传入 *sql.DB 而不是 ent 客户端：清理是跨表的批量删除，
// 用显式 SQL 能把「只删已同步 + 有子记录不删」写在同一条语句里。
func NewManager(db *sql.DB, f *File) (*Manager, error) {
	if db == nil {
		return nil, fmt.Errorf("retention: db 不能为空")
	}
	m := &Manager{
		db:       db,
		vacuum:   f.vacuumEnabled(),
		interval: purgeInterval,
		now:      time.Now,
	}
	for _, r := range ruleTemplates {
		m.rules = append(m.rules, rule{
			table: r.table,
			days:  f.daysFor(r.table),
			sql:   r.sql,
		})
	}
	return m, nil
}

// ruleTemplates 是固定顺序的清理语句。顺序即依赖顺序：
// 先删子记录，父记录的 NOT EXISTS 守卫才可能成立。
var ruleTemplates = []rule{
	{
		table: "bobbin_grades",
		sql: `DELETE FROM bobbin_grades
		      WHERE created_at < ? AND sync_status = 'synced'`,
	},
	{
		table: "bobbins",
		sql: `DELETE FROM bobbins
		      WHERE created_at < ? AND sync_status = 'synced'
		        AND NOT EXISTS (SELECT 1 FROM bobbin_grades g WHERE g.bobbin_id = bobbins.id)`,
	},
	{
		table: "cartons",
		sql: `DELETE FROM cartons
		      WHERE created_at < ? AND sync_status = 'synced'
		        AND NOT EXISTS (SELECT 1 FROM bobbins b WHERE b.carton_id = cartons.id)`,
	},
	{
		table: "barrels",
		sql: `DELETE FROM barrels
		      WHERE created_at < ? AND sync_status = 'synced'
		        AND NOT EXISTS (SELECT 1 FROM bobbins b WHERE b.barrel_id = barrels.id)`,
	},
	{
		table: "pallets",
		sql: `DELETE FROM pallets
		      WHERE created_at < ? AND sync_status = 'synced'
		        AND NOT EXISTS (SELECT 1 FROM bobbins b WHERE b.pallet_id = pallets.id)
		        AND NOT EXISTS (SELECT 1 FROM cartons c WHERE c.pallet_id = pallets.id)`,
	},
	{
		table: "doffings",
		sql: `DELETE FROM doffings
		      WHERE created_at < ? AND sync_status = 'synced'`,
	},
}

// PurgeOnce 执行一轮清理，返回各类被删除的行数。
//
// 某张表失败不阻断其它表：一张表的 schema 差异不应让整轮清理停摆；
// 错误会聚合返回，调用方记日志即可。
func (m *Manager) PurgeOnce(ctx context.Context) (map[string]int64, error) {
	cutoff := m.now()
	deleted := make(map[string]int64, len(m.rules))
	var firstErr error

	for _, r := range m.rules {
		if r.days <= 0 {
			continue // 0 = 永久保留
		}
		since := cutoff.AddDate(0, 0, -r.days)
		res, err := m.db.ExecContext(ctx, r.sql, since)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("清理 %s 失败: %w", r.table, err)
			}
			continue
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			deleted[r.table] = n
		}
	}

	if m.vacuum && len(deleted) > 0 {
		// VACUUM 不能在事务中执行；这里每轮清理后单独做一次。
		// 失败只影响文件回收，不影响正确性，因此只记录不返回错误。
		if _, err := m.db.ExecContext(ctx, "VACUUM"); err != nil {
			log.Printf("⚠️  保留期清理后 VACUUM 失败: %v", err)
		}
	}
	return deleted, firstErr
}

// Start 启动后台清理：先在后台跑一轮，之后每天一轮。
//
// 不在构造时自动启动：单测与只读进程不该带后台写 goroutine。
func (m *Manager) Start(ctx context.Context) {
	if m == nil {
		return
	}
	go func() {
		m.purgeAndLog(ctx, "启动")

		ticker := time.NewTicker(m.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.purgeAndLog(ctx, "定时")
			}
		}
	}()
}

func (m *Manager) purgeAndLog(ctx context.Context, reason string) {
	purgeCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	deleted, err := m.PurgeOnce(purgeCtx)
	if err != nil {
		log.Printf("⚠️  保留期清理(%s)失败: %v", reason, err)
	}
	if len(deleted) == 0 {
		return
	}
	log.Printf("🧹 保留期清理(%s): %v", reason, deleted)
}
