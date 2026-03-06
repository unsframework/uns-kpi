package function

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/GoogleCloudPlatform/functions-framework-go/functions"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ── Configuration ────────────────────────────────────────────────────
// Pure read function — queries PostgreSQL tables populated by:
//   uns-state        → uns_state table
//   uns-stoppage     → uns_stoppage table
//   uns-productivity → uns_productivity table
//   uns-input        → uns_input table
//
// No Valkey config needed — just DATABASE_URL.

var (
	ctx = context.Background()
	db  *pgxpool.Pool
)

func init() {
	// ── Postgres connection ──────────────────────────────────────────
	dbURL := envOrDefault("DATABASE_URL", "postgres://fnkit:fnkit@fnkit-postgres:5432/fnkit?sslmode=disable")
	var err error
	db, err = pgxpool.New(ctx, dbURL)
	if err != nil {
		log.Fatalf("[uns-kpi] Failed to create Postgres pool: %v", err)
	}

	if err := db.Ping(ctx); err != nil {
		log.Printf("[uns-kpi] Warning: Postgres not reachable: %v", err)
	} else {
		log.Printf("[uns-kpi] Connected to Postgres")
	}

	// ── Register HTTP function ───────────────────────────────────────
	functionName := envOrDefault("FUNCTION_TARGET", "uns-kpi")
	functions.HTTP(functionName, kpiHandler)
	log.Printf("[uns-kpi] Registered HTTP function: %s", functionName)
}

// ── HTTP Handler ─────────────────────────────────────────────────────
// GET /uns-kpi
//   ?machine=cnc-01          → filter by machine
//   ?area=area1              → filter by area
//   ?from=2026-02-26T00:00Z  → start time (default: 24h ago)
//   ?to=2026-02-26T23:59Z    → end time (default: now)
//   ?hours=8                 → shorthand: last N hours (overrides from/to)
//
// Returns computed KPIs from all tables.

func kpiHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// Parse query params
	machine := r.URL.Query().Get("machine")
	area := r.URL.Query().Get("area")
	fromStr := r.URL.Query().Get("from")
	toStr := r.URL.Query().Get("to")
	hoursStr := r.URL.Query().Get("hours")

	now := time.Now().UTC()
	var from, to time.Time

	// Default: last 24 hours
	to = now
	from = now.Add(-24 * time.Hour)

	// Override with hours shorthand
	if hoursStr != "" {
		var hours int
		fmt.Sscanf(hoursStr, "%d", &hours)
		if hours > 0 {
			from = now.Add(-time.Duration(hours) * time.Hour)
		}
	}

	// Override with explicit from/to
	if fromStr != "" {
		if t, err := time.Parse(time.RFC3339, fromStr); err == nil {
			from = t
		}
	}
	if toStr != "" {
		if t, err := time.Parse(time.RFC3339, toStr); err == nil {
			to = t
		}
	}

	// Build filter clause
	filter := buildFilter(machine, area, from, to)

	// Compute all KPIs
	result := map[string]interface{}{
		"period": map[string]string{
			"from": from.Format(time.RFC3339),
			"to":   to.Format(time.RFC3339),
		},
		"filters": map[string]string{
			"machine": machine,
			"area":    area,
		},
	}

	// 1. Utilisation
	if data, err := computeUtilisation(filter); err == nil {
		result["utilisation"] = data
	} else {
		log.Printf("[uns-kpi] utilisation error: %v", err)
		result["utilisation"] = map[string]string{"error": err.Error()}
	}

	// 2. Availability
	if data, err := computeAvailability(filter); err == nil {
		result["availability"] = data
	} else {
		log.Printf("[uns-kpi] availability error: %v", err)
		result["availability"] = map[string]string{"error": err.Error()}
	}

	// 3. Throughput
	if data, err := computeThroughput(filter); err == nil {
		result["throughput"] = data
	} else {
		log.Printf("[uns-kpi] throughput error: %v", err)
		result["throughput"] = map[string]string{"error": err.Error()}
	}

	// 4. Stoppage Pareto
	if data, err := computeStoppagePareto(filter); err == nil {
		result["stoppage_pareto"] = data
	} else {
		log.Printf("[uns-kpi] stoppage_pareto error: %v", err)
		result["stoppage_pareto"] = map[string]string{"error": err.Error()}
	}

	// 5. MTBF / MTTR
	if data, err := computeReliability(filter); err == nil {
		result["reliability"] = data
	} else {
		log.Printf("[uns-kpi] reliability error: %v", err)
		result["reliability"] = map[string]string{"error": err.Error()}
	}

	// 6. Scrap summary
	if data, err := computeScrap(filter); err == nil {
		result["scrap"] = data
	} else {
		log.Printf("[uns-kpi] scrap error: %v", err)
		result["scrap"] = map[string]string{"error": err.Error()}
	}

	result["computed_at"] = now.Format(time.RFC3339)

	writeJSON(w, http.StatusOK, result)
}

// ── Filter Builder ───────────────────────────────────────────────────

type queryFilter struct {
	Machine string
	Area    string
	From    time.Time
	To      time.Time
}

func buildFilter(machine, area string, from, to time.Time) queryFilter {
	return queryFilter{
		Machine: machine,
		Area:    area,
		From:    from,
		To:      to,
	}
}

// Helper to build WHERE clause fragments for each table
func (f queryFilter) stateWhere(prefix string) (string, []interface{}) {
	where := fmt.Sprintf("%s.started_at >= $1 AND %s.ended_at <= $2", prefix, prefix)
	params := []interface{}{f.From, f.To}
	idx := 3

	if f.Machine != "" {
		where += fmt.Sprintf(" AND %s.machine = $%d", prefix, idx)
		params = append(params, f.Machine)
		idx++
	}
	if f.Area != "" {
		where += fmt.Sprintf(" AND %s.area = $%d", prefix, idx)
		params = append(params, f.Area)
		idx++
	}

	return where, params
}

func (f queryFilter) productivityWhere(prefix string) (string, []interface{}) {
	where := fmt.Sprintf("%s.started_at >= $1 AND %s.ended_at <= $2", prefix, prefix)
	params := []interface{}{f.From, f.To}
	idx := 3

	if f.Machine != "" {
		where += fmt.Sprintf(" AND %s.machine = $%d", prefix, idx)
		params = append(params, f.Machine)
		idx++
	}
	if f.Area != "" {
		where += fmt.Sprintf(" AND %s.area = $%d", prefix, idx)
		params = append(params, f.Area)
		idx++
	}

	return where, params
}

func (f queryFilter) inputWhere(prefix string) (string, []interface{}) {
	where := fmt.Sprintf("%s.logged_at >= $1 AND %s.logged_at <= $2", prefix, prefix)
	params := []interface{}{f.From, f.To}
	idx := 3

	if f.Machine != "" {
		where += fmt.Sprintf(" AND %s.machine = $%d", prefix, idx)
		params = append(params, f.Machine)
		idx++
	}
	if f.Area != "" {
		where += fmt.Sprintf(" AND %s.area = $%d", prefix, idx)
		params = append(params, f.Area)
		idx++
	}

	return where, params
}

// ── KPI: Utilisation ─────────────────────────────────────────────────
// ACTIVE time / total tracked time per machine

func computeUtilisation(f queryFilter) (interface{}, error) {
	where, params := f.stateWhere("s")

	query := fmt.Sprintf(`
		SELECT s.machine,
			ROUND(SUM(s.duration_s)::numeric, 1) AS total_seconds,
			ROUND(SUM(CASE WHEN s.state = 'ACTIVE' THEN s.duration_s ELSE 0 END)::numeric, 1) AS active_seconds,
			ROUND(
				SUM(CASE WHEN s.state = 'ACTIVE' THEN s.duration_s ELSE 0 END) /
				NULLIF(SUM(s.duration_s), 0) * 100, 1
			) AS utilisation_pct
		FROM uns_state s
		WHERE %s
		GROUP BY s.machine
		ORDER BY utilisation_pct DESC
	`, where)

	return queryToMaps(query, params)
}

// ── KPI: Availability ────────────────────────────────────────────────
// (total time - unplanned downtime) / total time per machine

func computeAvailability(f queryFilter) (interface{}, error) {
	where, params := f.stateWhere("s")

	query := fmt.Sprintf(`
		SELECT s.machine,
			ROUND(SUM(s.duration_s)::numeric, 1) AS total_seconds,
			ROUND(SUM(CASE WHEN sp.category = 'unplanned' THEN s.duration_s ELSE 0 END)::numeric, 1) AS unplanned_seconds,
			ROUND(SUM(CASE WHEN sp.category = 'planned' THEN s.duration_s ELSE 0 END)::numeric, 1) AS planned_downtime_seconds,
			ROUND(
				(SUM(s.duration_s) - SUM(CASE WHEN sp.category = 'unplanned' THEN s.duration_s ELSE 0 END)) /
				NULLIF(SUM(s.duration_s), 0) * 100, 1
			) AS availability_pct
		FROM uns_state s
		LEFT JOIN uns_stoppage sp ON sp.state_id = s.id
		WHERE %s
		GROUP BY s.machine
		ORDER BY availability_pct DESC
	`, where)

	return queryToMaps(query, params)
}

// ── KPI: Throughput ──────────────────────────────────────────────────
// Parts per hour, target attainment per machine

func computeThroughput(f queryFilter) (interface{}, error) {
	where, params := f.productivityWhere("p")

	query := fmt.Sprintf(`
		SELECT p.machine,
			COUNT(*) AS runs,
			SUM(p.parts_completed) AS total_parts,
			SUM(p.parts_target) AS total_target,
			ROUND(AVG(p.target_pct)::numeric, 1) AS avg_target_pct,
			ROUND(AVG(p.parts_per_hour)::numeric, 1) AS avg_parts_per_hour,
			ROUND(SUM(p.run_duration_s)::numeric, 0) AS total_run_seconds
		FROM uns_productivity p
		WHERE %s
		GROUP BY p.machine
		ORDER BY total_parts DESC
	`, where)

	return queryToMaps(query, params)
}

// ── KPI: Stoppage Pareto ─────────────────────────────────────────────
// Top stoppage reasons by total duration

func computeStoppagePareto(f queryFilter) (interface{}, error) {
	where, params := f.stateWhere("s")

	// Rewrite where for stoppage table
	stoppageWhere := fmt.Sprintf("sp.started_at >= $1 AND sp.ended_at <= $2")
	idx := 3
	if f.Machine != "" {
		stoppageWhere += fmt.Sprintf(" AND sp.machine = $%d", idx)
		idx++
	}
	if f.Area != "" {
		stoppageWhere += fmt.Sprintf(" AND sp.area = $%d", idx)
		idx++
	}
	_ = where // use stoppageWhere instead

	query := fmt.Sprintf(`
		SELECT sp.reason_code,
			sp.category,
			COUNT(*) AS count,
			ROUND(SUM(sp.duration_s)::numeric, 1) AS total_seconds,
			ROUND(SUM(sp.duration_s)::numeric / 60, 1) AS total_minutes,
			ROUND(AVG(sp.duration_s)::numeric, 1) AS avg_seconds
		FROM uns_stoppage sp
		WHERE %s
		GROUP BY sp.reason_code, sp.category
		ORDER BY total_seconds DESC
		LIMIT 20
	`, stoppageWhere)

	return queryToMaps(query, params)
}

// ── KPI: Reliability (MTBF / MTTR) ──────────────────────────────────
// MTBF = avg duration of ACTIVE states that ended in ALARM
// MTTR = avg duration of ALARM states

func computeReliability(f queryFilter) (interface{}, error) {
	where, params := f.stateWhere("s")

	query := fmt.Sprintf(`
		SELECT s.machine,
			ROUND(AVG(CASE WHEN s.state = 'ACTIVE' AND s.next_state = 'ALARM' THEN s.duration_s END)::numeric / 60, 1) AS mtbf_minutes,
			ROUND(AVG(CASE WHEN s.state = 'ALARM' THEN s.duration_s END)::numeric / 60, 1) AS mttr_minutes,
			COUNT(*) FILTER (WHERE s.state = 'ALARM') AS alarm_count,
			COUNT(*) FILTER (WHERE s.state = 'ACTIVE' AND s.next_state = 'ALARM') AS failures
		FROM uns_state s
		WHERE %s
		GROUP BY s.machine
		HAVING COUNT(*) FILTER (WHERE s.state = 'ALARM') > 0
		ORDER BY s.machine
	`, where)

	return queryToMaps(query, params)
}

// ── KPI: Scrap ───────────────────────────────────────────────────────
// Scrap counts from manual input

func computeScrap(f queryFilter) (interface{}, error) {
	where, params := f.inputWhere("i")

	query := fmt.Sprintf(`
		SELECT i.machine,
			COUNT(*) AS scrap_entries,
			COALESCE(SUM((i.data->>'quantity')::int), 0) AS total_scrap
		FROM uns_input i
		WHERE %s AND i.input_type = 'scrap'
		GROUP BY i.machine
		ORDER BY total_scrap DESC
	`, where)

	return queryToMaps(query, params)
}

// ── Query Helper ─────────────────────────────────────────────────────
// Executes a query and returns results as []map[string]interface{}

func queryToMaps(query string, params []interface{}) ([]map[string]interface{}, error) {
	rows, err := db.Query(ctx, query, params...)
	if err != nil {
		return nil, fmt.Errorf("query failed: %w", err)
	}
	defer rows.Close()

	fieldDescs := rows.FieldDescriptions()
	var results []map[string]interface{}

	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, fmt.Errorf("row scan failed: %w", err)
		}

		row := make(map[string]interface{})
		for i, fd := range fieldDescs {
			row[string(fd.Name)] = values[i]
		}
		results = append(results, row)
	}

	if results == nil {
		results = []map[string]interface{}{}
	}

	return results, nil
}

// ── Helpers ──────────────────────────────────────────────────────────

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}
