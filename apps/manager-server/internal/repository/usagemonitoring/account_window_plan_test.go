package usagemonitoring

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
)

// Full days come from the daily rollup. Reaching their few exceptions through
// the account index would fetch every event row of those days.
func TestAccountWindowReadsRollupDaysThroughMarkerIndex(t *testing.T) {
	db, err := sqliterepo.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqliterepo.RunDerivedStartupMaintenance(context.Background(), db); err != nil {
		t.Fatalf("run post-listen startup maintenance: %v", err)
	}

	query, args := accountWindowEventSourceSQL([]AccountWindowUsageQuery{{
		FromMS: 1, ToMS: 10 * 86_400_000, AuthFileSnapshot: "auth.json", AuthIndex: "auth-1", AuthProviderSnapshot: "openai",
	}}, 100, true, 100, true)
	rows, err := db.Query("explain query plan "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan = append(plan, detail)
	}
	if joined := strings.Join(plan, "\n"); !strings.Contains(joined, "idx_usage_monitoring_event_projection_codex_marker") {
		t.Fatalf("account window plan does not use the marker index:\n%s", joined)
	}
}
