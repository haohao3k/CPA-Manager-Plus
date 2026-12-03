package usageevent

import (
	"context"
	"fmt"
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

	// The raw form of the statements: what runs while the analytics cube is
	// rebuilding or cannot answer the filter.
	raw := func(filter AnalyticsFilter, body string) (string, []any) {
		where, args := analyticsWhere(filter)
		cte, cteArgs := factSource{filter: filter, where: where, args: args}.cte()
		return cte + "\n" + body, cteArgs
	}
	all := AnalyticsFilter{FromMS: 1, ToMS: 2, IncludeFailed: true}
	heatmap, heatmapArgs := raw(all, heatmapSelect)
	credential, credentialArgs := raw(all, credentialModelStatsSelect)
	// The per-key trend narrows by API key, which the latency-only index lacks.
	keyWhere, keyArgs := analyticsWhere(AnalyticsFilter{FromMS: 1, ToMS: 2, APIKeyHashes: []string{"key"}})
	for name, scan := range map[string]struct {
		query string
		args  []any
	}{
		"heatmap":                     {heatmap, heatmapArgs},
		"credential stats":            {credential, credentialArgs},
		"API key latency percentiles": {fmt.Sprintf(latencyPerfSQL(t, "LatencyPercentilesWithFilter"), keyWhere), keyArgs},
	} {
		rows, err := db.Query("explain query plan "+scan.query, scan.args...)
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

	// With the cube, raw rows are only the leftovers: reaching them must not
	// scan usage_events, or the cube saves nothing.
	filter := AnalyticsFilter{FromMS: 1, ToMS: 9 * analyticsCubeHourMS, IncludeFailed: true}
	where, args := analyticsWhere(filter)
	cte, cteArgs := factSource{
		cube: true, coreFromMS: analyticsCubeHourMS, coreToMS: 8 * analyticsCubeHourMS,
		filter: filter, where: where, args: args,
	}.cte()
	rows, err := db.Query("explain query plan "+cte+"\n"+heatmapSelect, cteArgs...)
	if err != nil {
		t.Fatalf("explain cube statement: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan cube plan: %v", err)
		}
		if strings.HasPrefix(detail, "SCAN usage_events") || strings.HasPrefix(detail, "SCAN e ") {
			t.Errorf("cube statement scans raw events: %s", detail)
		}
	}
}
