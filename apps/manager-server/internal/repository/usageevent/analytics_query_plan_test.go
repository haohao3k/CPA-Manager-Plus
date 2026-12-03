package usageevent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
)

// A scan that falls back to table rows reads every raw payload in the range and
// outlives the panel's request timeout on real databases.
func TestFullRangeAnalyticsScansUseCoveringIndex(t *testing.T) {
	db, err := sqliterepo.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqliterepo.RunDerivedStartupMaintenance(context.Background(), db); err != nil {
		t.Fatalf("run post-listen startup maintenance: %v", err)
	}

	where, args := analyticsWhere(AnalyticsFilter{FromMS: 1, ToMS: 2, IncludeFailed: true})
	for name, query := range map[string]string{
		"heatmap":          heatmapQuery(where),
		"credential stats": credentialModelStatsQuery(where),
	} {
		rows, err := db.Query("explain query plan "+query, args...)
		if err != nil {
			t.Fatalf("explain %s: %v", name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatalf("scan %s plan: %v", name, err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("close %s plan: %v", name, err)
		}
		if joined := strings.Join(plan, "\n"); !strings.Contains(joined, "usage_events USING COVERING INDEX idx_usage_events_analytics_cover") {
			t.Errorf("%s plan does not use the covering index:\n%s", name, joined)
		}
	}
}
