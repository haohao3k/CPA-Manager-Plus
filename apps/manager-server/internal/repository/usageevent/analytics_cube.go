package usageevent

// The analytics cube is usage_events grouped by UTC hour and by every column
// analytics queries filter or group on. Its size follows the number of distinct
// hour/model/credential/key combinations, not the number of requests, so long
// analytics ranges stay fast as history grows. Latency and TTFT samples are kept
// per cell, which keeps percentiles exact.
//
// Queries read a "facts" relation: raw events projected one row each, plus (when
// the cube can serve the filter) one row per cube cell. The raw rows then cover
// only what the cube cannot: partial hours at the range edges, events newer than
// the cube watermark, and hours invalidated by a later raw update or delete.

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usagepricing"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

const (
	AnalyticsCubeRollupName    = "analytics_hourly_v1"
	AnalyticsCubeSchemaVersion = 1

	AnalyticsCubeTable      = "usage_analytics_hourly_v1"
	AnalyticsCubeDirtyTable = "usage_analytics_hourly_dirty_v1"
	analyticsCubeHourMS     = int64(time.Hour / time.Millisecond)
)

// analyticsFactDimensions must match the cube primary key (after timestamp_ms).
var analyticsFactDimensions = []string{
	"model", "requested_model", "analytics_model_value", "billing_model_value", "pricing_model_value",
	"context_threshold_tokens_value", "service_tier", "api_key_hash", "provider", "auth_provider_snapshot",
	"auth_file_snapshot", "auth_index", "source", "source_hash", "account_snapshot", "auth_label_snapshot",
	"auth_account_id_snapshot", "auth_project_id_snapshot", "executor_type", "failed",
}

// analyticsFactMeasures are additive across rows, except first_seen_ms (min)
// and last_seen_ms (max).
var analyticsFactMeasures = []string{
	"calls", "input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens", "cache_read_tokens",
	"cache_creation_tokens", "long_input_tokens", "long_output_tokens", "long_cached_tokens",
	"long_cache_read_tokens", "long_cache_creation_tokens", "total_tokens", "zero_token_calls",
	"latency_sum_ms", "latency_samples", "first_seen_ms", "last_seen_ms",
}

var analyticsFactColumns = "timestamp_ms, " + strings.Join(analyticsFactDimensions, ", ") + ", " +
	strings.Join(analyticsFactMeasures, ", ")

// analyticsRawFactSelect projects banded_usage_events into fact rows. The
// rollup is the grouped form of exactly this projection.
var analyticsRawFactSelect = `select
	timestamp_ms,
	coalesce(model, '') as model,
	coalesce(requested_model, '') as requested_model,
	analytics_model_value,
	billing_model_value,
	pricing_model_value,
	context_threshold_tokens_value,
	coalesce(service_tier, '') as service_tier,
	coalesce(api_key_hash, '') as api_key_hash,
	coalesce(provider, '') as provider,
	coalesce(auth_provider_snapshot, '') as auth_provider_snapshot,
	coalesce(auth_file_snapshot, '') as auth_file_snapshot,
	coalesce(auth_index, '') as auth_index,
	coalesce(source, '') as source,
	coalesce(source_hash, '') as source_hash,
	coalesce(account_snapshot, '') as account_snapshot,
	coalesce(auth_label_snapshot, '') as auth_label_snapshot,
	coalesce(auth_account_id_snapshot, '') as auth_account_id_snapshot,
	coalesce(auth_project_id_snapshot, '') as auth_project_id_snapshot,
	coalesce(executor_type, '') as executor_type,
	failed,
	1 as calls,
	coalesce(` + normalizedInputExpr + `, 0) as input_tokens,
	coalesce(output_tokens, 0) as output_tokens,
	coalesce(reasoning_tokens, 0) as reasoning_tokens,
	coalesce(` + compatCachedExpr + `, 0) as cached_tokens,
	coalesce(cache_read_tokens, 0) as cache_read_tokens,
	coalesce(cache_creation_tokens, 0) as cache_creation_tokens,
	coalesce(` + longInputExpr + `, 0) as long_input_tokens,
	coalesce(` + longOutputExpr + `, 0) as long_output_tokens,
	coalesce(` + longCachedExpr + `, 0) as long_cached_tokens,
	coalesce(` + longCacheReadExpr + `, 0) as long_cache_read_tokens,
	coalesce(` + longCacheCreationExpr + `, 0) as long_cache_creation_tokens,
	coalesce(total_tokens, 0) as total_tokens,
	case when total_tokens = 0 and failed = 0 then 1 else 0 end as zero_token_calls,
	case when latency_ms > 0 then latency_ms else 0 end as latency_sum_ms,
	case when latency_ms > 0 then 1 else 0 end as latency_samples,
	timestamp_ms as first_seen_ms,
	timestamp_ms as last_seen_ms`

// factSource describes where one analytics statement reads its rows from.
type factSource struct {
	cube       bool
	coreFromMS int64
	coreToMS   int64
	filter     AnalyticsFilter
	where      string
	args       []any
}

func analyticsCubeSupportsFilter(filter AnalyticsFilter) bool {
	return strings.TrimSpace(filter.SearchQuery) == "" &&
		len(filter.HeaderErrorKinds) == 0 &&
		len(filter.HeaderErrorCodes) == 0 &&
		len(filter.HeaderQuotaPlans) == 0 &&
		len(filter.HeaderTraceIDs) == 0 &&
		filter.MinLatencyMS == 0 &&
		strings.TrimSpace(filter.CacheStatus) == ""
}

// factSource picks the cube when it can answer the filter exactly. bucket is ""
// for queries that never look at row timestamps, or "hour"/"day" when rows are
// assigned to local calendar buckets: a cube hour must then not straddle two.
func (r *repository) factSource(ctx context.Context, filter AnalyticsFilter, bucket string, location *time.Location) (factSource, error) {
	where, args := analyticsWhere(filter)
	source := factSource{filter: filter, where: where, args: args}
	if !analyticsCubeSupportsFilter(filter) {
		return source, nil
	}

	var schemaVersion int
	var revision, status string
	err := r.db.QueryRowContext(ctx, `select schema_version, structure_revision, status
		from usage_monitoring_rollup_state where rollup_name = ?`, AnalyticsCubeRollupName).
		Scan(&schemaVersion, &revision, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return source, nil
	}
	if err != nil {
		return source, err
	}
	// While rebuilding, almost everything would be an unindexed "newer than the
	// watermark" read, so the plain raw query is the cheaper exact answer.
	if schemaVersion != AnalyticsCubeSchemaVersion || (status != "ready" && status != "catching_up") {
		return source, nil
	}
	currentRevision, err := usagepricing.StructureRevision(ctx, r.db)
	if err != nil {
		return source, err
	}
	if revision != currentRevision {
		return source, nil
	}

	var oldestMS sql.NullInt64
	if err := r.db.QueryRowContext(ctx, `select min(timestamp_ms) from usage_events`).Scan(&oldestMS); err != nil {
		return source, err
	}
	coreFromMS, coreToMS := usage.AnalyticsFullUTCHourRange(filter.FromMS, filter.ToMS)
	if coreFromMS >= coreToMS {
		return source, nil
	}
	// "All" ranges start decades before the data; do not walk empty hours. A
	// range ending before the data (a comparison window) leaves an empty core,
	// which the cube answers as fast as any other.
	if oldest := oldestMS.Int64 - oldestMS.Int64%analyticsCubeHourMS; oldestMS.Valid && coreFromMS < oldest {
		coreFromMS = min(oldest, coreToMS)
	}
	if bucket != "" && coreFromMS < coreToMS && !usage.CanMapUTCWholeHours(coreFromMS, coreToMS, bucket, location) {
		return source, nil
	}
	source.cube = true
	source.coreFromMS = coreFromMS
	source.coreToMS = coreToMS
	return source, nil
}

// AnalyticsCubeServes reports whether queries for filter are answered from the
// cube, so their cost does not grow with the number of events in the range.
func (r *repository) AnalyticsCubeServes(ctx context.Context, filter AnalyticsFilter) (bool, error) {
	source, err := r.factSource(ctx, filter, "", nil)
	return source.cube, err
}

// rawIDsCTE lists the events the cube does not answer for. It is evaluated in
// the same statement as the cube rows, so a concurrent catch-up cannot make an
// event counted twice or missed.
func (s factSource) rawIDsCTE() (string, []any) {
	watermark := `coalesce((select backfill_last_event_id from usage_monitoring_rollup_state where rollup_name = '` + AnalyticsCubeRollupName + `'), 0)`
	query := `raw_ids(id) as (
	select id from usage_events where timestamp_ms >= ? and timestamp_ms < ?
	union all
	select id from usage_events where timestamp_ms >= ? and timestamp_ms < ?
	union all
	select id from usage_events not indexed where id > ` + watermark + ` and +timestamp_ms >= ? and +timestamp_ms < ?
	union all
	select e.id from ` + AnalyticsCubeDirtyTable + ` d
		join usage_events e on e.timestamp_ms >= d.hour_ms and e.timestamp_ms < d.hour_ms + ` + strconv.FormatInt(analyticsCubeHourMS, 10) + `
		where d.hour_ms >= ? and d.hour_ms < ?
)`
	return query, []any{
		s.filter.FromMS, s.coreFromMS,
		s.coreToMS, s.filter.ToMS,
		s.coreFromMS, s.coreToMS,
		s.coreFromMS, s.coreToMS,
	}
}

func (s factSource) cubeWhere() (string, []any) {
	where := s.where + ` and timestamp_ms >= ? and timestamp_ms < ?
		and timestamp_ms not in (select hour_ms from ` + AnalyticsCubeDirtyTable + `)`
	args := append(slices.Clone(s.args), s.coreFromMS, s.coreToMS)
	return where, args
}

// cte returns "with ..., facts as (...)" holding exactly the filtered rows.
func (s factSource) cte() (string, []any) {
	condition := strings.TrimPrefix(s.where, "where ")
	if !s.cube {
		return pricingBandedUsageEventsCTEWithBaseFilter(condition) + `, facts as (
` + analyticsRawFactSelect + `
from banded_usage_events
)`, slices.Clone(s.args)
	}
	rawIDs, args := s.rawIDsCTE()
	banded := pricingBandedUsageEventsCTEWithBaseFilter("id in (select id from raw_ids) and " + condition)
	cubeWhere, cubeArgs := s.cubeWhere()
	args = append(args, s.args...)
	args = append(args, cubeArgs...)
	return "with " + rawIDs + ", " + strings.TrimPrefix(banded, "with ") + `, facts as (
` + analyticsRawFactSelect + `
from banded_usage_events
union all
select ` + analyticsFactColumns + ` from ` + AnalyticsCubeTable + ` ` + cubeWhere + `
)`, args
}

func (r *repository) queryFacts(ctx context.Context, filter AnalyticsFilter, bucket string, location *time.Location, body string) (*sql.Rows, error) {
	source, err := r.factSource(ctx, filter, bucket, location)
	if err != nil {
		return nil, err
	}
	cte, args := source.cte()
	return r.db.QueryContext(ctx, cte+"\n"+body, args...)
}

// latencySamples holds the positive latency and TTFT values of one bucket.
type latencySamples struct {
	latency []int64
	ttft    []int64
}

// cubeLatencySamples returns every latency/TTFT sample in the range, grouped by
// bucketOf. source.cube must be true.
func (r *repository) cubeLatencySamples(ctx context.Context, source factSource, bucketOf func(int64) int64) (map[int64]*latencySamples, error) {
	rawIDs, args := source.rawIDsCTE()
	cubeWhere, cubeArgs := source.cubeWhere()
	args = append(args, cubeArgs...)
	args = append(args, source.args...)
	rows, err := r.db.QueryContext(ctx, `with `+rawIDs+`
select timestamp_ms, latency_values, ttft_values from `+AnalyticsCubeTable+` `+cubeWhere+`
union all
select timestamp_ms,
	case when latency_ms > 0 then latency_ms else '' end,
	case when ttft_ms > 0 then ttft_ms else '' end
from usage_events `+source.where+` and id in (select id from raw_ids)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	buckets := map[int64]*latencySamples{}
	var latency, ttft sql.RawBytes
	for rows.Next() {
		var timestampMS int64
		if err := rows.Scan(&timestampMS, &latency, &ttft); err != nil {
			return nil, err
		}
		if len(latency) == 0 && len(ttft) == 0 {
			continue
		}
		key := bucketOf(timestampMS)
		bucket := buckets[key]
		if bucket == nil {
			bucket = &latencySamples{}
			buckets[key] = bucket
		}
		bucket.latency = appendSamples(bucket.latency, latency)
		bucket.ttft = appendSamples(bucket.ttft, ttft)
	}
	return buckets, rows.Err()
}

// appendSamples parses a comma separated list of positive integers.
func appendSamples(values []int64, list []byte) []int64 {
	var value int64
	for _, char := range list {
		if char == ',' {
			values = append(values, value)
			value = 0
			continue
		}
		value = value*10 + int64(char-'0')
	}
	if len(list) > 0 {
		values = append(values, value)
	}
	return values
}

// nearestRank95 is the same nearest-rank percentile the raw queries compute.
func nearestRank95(values []int64) (float64, bool) {
	if len(values) == 0 {
		return 0, false
	}
	slices.Sort(values)
	return float64(values[(len(values)*95+99)/100-1]), true
}

// UpsertAnalyticsCubeRange adds events with afterID < id <= throughID.
func UpsertAnalyticsCubeRange(ctx context.Context, tx *sql.Tx, afterID, throughID int64) error {
	return upsertAnalyticsCube(ctx, tx, "id > ? and id <= ?", afterID, throughID)
}

func upsertAnalyticsCube(ctx context.Context, tx *sql.Tx, condition string, args ...any) error {
	dimensions := strings.Join(analyticsFactDimensions, ", ")
	sums := make([]string, 0, len(analyticsFactMeasures))
	updates := make([]string, 0, len(analyticsFactMeasures)+2)
	for _, column := range analyticsFactMeasures {
		if column == "first_seen_ms" || column == "last_seen_ms" {
			pick := "max"
			if column == "first_seen_ms" {
				pick = "min"
			}
			sums = append(sums, pick+"("+column+")")
			updates = append(updates, column+" = "+pick+"("+column+", excluded."+column+")")
			continue
		}
		sums = append(sums, "sum("+column+")")
		updates = append(updates, column+" = "+column+" + excluded."+column)
	}
	for _, column := range []string{"latency_values", "ttft_values"} {
		updates = append(updates, column+" = "+column+
			" || case when "+column+" != '' and excluded."+column+" != '' then ',' else '' end || excluded."+column)
	}
	query := pricingBandedUsageEventsCTEWithBaseFilter(condition) + `, facts as (
` + analyticsRawFactSelect + `,
	case when latency_ms > 0 then latency_ms end as latency_value,
	case when ttft_ms > 0 then ttft_ms end as ttft_value
from banded_usage_events
)
insert into ` + AnalyticsCubeTable + ` (` + analyticsFactColumns + `, latency_values, ttft_values)
select timestamp_ms - timestamp_ms % ` + strconv.FormatInt(analyticsCubeHourMS, 10) + ` as hour_ms, ` + dimensions + `, ` +
		strings.Join(sums, ", ") + `,
	coalesce(group_concat(latency_value), ''),
	coalesce(group_concat(ttft_value), '')
from facts
where true
group by hour_ms, ` + dimensions + `
on conflict(timestamp_ms, ` + dimensions + `) do update set ` + strings.Join(updates, ", ")
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}

// RepairAnalyticsCube recomputes up to limit hours whose raw events were
// updated or deleted after they entered the cube. It returns the hours left.
func RepairAnalyticsCube(ctx context.Context, tx *sql.Tx, limit int) (int, error) {
	rows, err := tx.QueryContext(ctx, `select hour_ms from `+AnalyticsCubeDirtyTable+` order by hour_ms limit ?`, limit)
	if err != nil {
		return 0, err
	}
	hours := make([]int64, 0, limit)
	for rows.Next() {
		var hour int64
		if err := rows.Scan(&hour); err != nil {
			_ = rows.Close()
			return 0, err
		}
		hours = append(hours, hour)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	var watermark int64
	if err := tx.QueryRowContext(ctx, `select backfill_last_event_id from usage_monitoring_rollup_state
		where rollup_name = ?`, AnalyticsCubeRollupName).Scan(&watermark); err != nil {
		return 0, err
	}
	for _, hour := range hours {
		if _, err := tx.ExecContext(ctx, `delete from `+AnalyticsCubeTable+` where timestamp_ms = ?`, hour); err != nil {
			return 0, err
		}
		if err := upsertAnalyticsCube(ctx, tx, "timestamp_ms >= ? and timestamp_ms < ? and id <= ?",
			hour, hour+analyticsCubeHourMS, watermark); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `delete from `+AnalyticsCubeDirtyTable+` where hour_ms = ?`, hour); err != nil {
			return 0, err
		}
	}
	var remaining int
	err = tx.QueryRowContext(ctx, `select count(*) from `+AnalyticsCubeDirtyTable).Scan(&remaining)
	return remaining, err
}

// ClearAnalyticsCube drops all derived rows before a rebuild.
func ClearAnalyticsCube(ctx context.Context, tx *sql.Tx) error {
	for _, table := range []string{AnalyticsCubeTable, AnalyticsCubeDirtyTable} {
		if _, err := tx.ExecContext(ctx, `delete from `+table); err != nil {
			return err
		}
	}
	return nil
}
