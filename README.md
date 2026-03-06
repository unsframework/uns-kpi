# uns-kpi — KPI Calculator & Reporter

A Go HTTP function that computes manufacturing KPIs by querying PostgreSQL tables populated by the other UNS functions. Pure read — no cache, no config, just SQL.

## How It Works

```
GET /uns-kpi?hours=8&machine=cnc-01
    │
    ▼
┌─────────────────────────────────────────────┐
│  uns-kpi (Go HTTP function)                 │
│                                             │
│  Queries PostgreSQL tables:                 │
│  • uns_state        → utilisation, MTBF/R   │
│  • uns_stoppage     → availability, pareto  │
│  • uns_productivity → throughput, targets    │
│  • uns_input        → scrap counts          │
│                                             │
│  Computes per-machine KPIs:                 │
│  1. Utilisation %                           │
│  2. Availability %                          │
│  3. Throughput (parts/hr, target %)         │
│  4. Stoppage Pareto (top reasons)           │
│  5. Reliability (MTBF, MTTR)               │
│  6. Scrap summary                           │
│                                             │
│  Returns single JSON response               │
└─────────────────────────────────────────────┘
               │
               ▼
          PostgreSQL (read-only)
```

## KPIs Computed

| KPI | Source Table | Calculation |
| --- | ----------- | ----------- |
| **Utilisation %** | uns_state | ACTIVE time / total tracked time |
| **Availability %** | uns_state + uns_stoppage | (total - unplanned downtime) / total |
| **Throughput** | uns_productivity | parts/hr, target attainment % |
| **Stoppage Pareto** | uns_stoppage | top reasons ranked by total duration |
| **MTBF** | uns_state | avg ACTIVE duration before ALARM |
| **MTTR** | uns_state | avg ALARM duration |
| **Scrap** | uns_input | total scrap count per machine |

## API Usage

### Basic — last 24 hours, all machines

```bash
curl https://api.fnkit.dev/uns-kpi
```

### Last 8 hours

```bash
curl "https://api.fnkit.dev/uns-kpi?hours=8"
```

### Specific machine

```bash
curl "https://api.fnkit.dev/uns-kpi?machine=cnc-01&hours=8"
```

### Specific area

```bash
curl "https://api.fnkit.dev/uns-kpi?area=area1&hours=24"
```

### Explicit time range

```bash
curl "https://api.fnkit.dev/uns-kpi?from=2026-02-26T06:00:00Z&to=2026-02-26T14:00:00Z"
```

## API Response

```json
{
  "period": {
    "from": "2026-02-25T15:00:00Z",
    "to": "2026-02-26T15:00:00Z"
  },
  "filters": {
    "machine": "",
    "area": ""
  },
  "utilisation": [
    {
      "machine": "cnc-04",
      "total_seconds": 86400.0,
      "active_seconds": 62208.0,
      "utilisation_pct": 72.0
    },
    {
      "machine": "cnc-01",
      "total_seconds": 86400.0,
      "active_seconds": 51840.0,
      "utilisation_pct": 60.0
    }
  ],
  "availability": [
    {
      "machine": "cnc-04",
      "total_seconds": 86400.0,
      "unplanned_seconds": 3600.0,
      "planned_downtime_seconds": 20592.0,
      "availability_pct": 95.8
    }
  ],
  "throughput": [
    {
      "machine": "cnc-04",
      "runs": 12,
      "total_parts": 4800,
      "total_target": 6000,
      "avg_target_pct": 80.0,
      "avg_parts_per_hour": 60.0,
      "total_run_seconds": 43200
    }
  ],
  "stoppage_pareto": [
    { "reason_code": "NO_WORK", "category": "planned", "count": 24, "total_seconds": 14400.0, "total_minutes": 240.0, "avg_seconds": 600.0 },
    { "reason_code": "SETUP", "category": "planned", "count": 18, "total_seconds": 7200.0, "total_minutes": 120.0, "avg_seconds": 400.0 },
    { "reason_code": "FAULT", "category": "unplanned", "count": 6, "total_seconds": 1800.0, "total_minutes": 30.0, "avg_seconds": 300.0 }
  ],
  "reliability": [
    {
      "machine": "cnc-01",
      "mtbf_minutes": 45.0,
      "mttr_minutes": 8.5,
      "alarm_count": 3,
      "failures": 3
    }
  ],
  "scrap": [
    { "machine": "cnc-01", "scrap_entries": 5, "total_scrap": 12 }
  ],
  "computed_at": "2026-02-26T15:00:00Z"
}
```

## Query Parameters

| Parameter | Default | Description |
| --------- | ------- | ----------- |
| `machine`  | (all)   | Filter by machine name |
| `area`     | (all)   | Filter by area |
| `hours`    | 24      | Shorthand: last N hours |
| `from`     | 24h ago | Start time (RFC3339) |
| `to`       | now     | End time (RFC3339) |

Priority: `from`/`to` override `hours` if both provided.

## Data Dependencies

This function is **read-only** — it queries tables populated by:

| Table | Populated By | Data |
| ----- | ------------ | ---- |
| `uns_state` | [uns-state](../uns-state/) | Machine state durations |
| `uns_stoppage` | [uns-stoppage](../uns-stoppage/) | Stoppage reasons + categories |
| `uns_productivity` | [uns-productivity](../uns-productivity/) | Production runs + throughput |
| `uns_input` | [uns-input](../uns-input/) | Manual entries (scrap, notes) |

All tables must exist for the queries to succeed. If a table doesn't exist yet, that KPI section will return an error message instead of data.

## Quick Start

```bash
# Ensure fnkit-network and postgres are running
docker network create fnkit-network 2>/dev/null || true
# (other uns-* functions should be running and populating tables)

# Build and start
docker compose up -d

# Check logs
docker logs -f uns-kpi

# Get KPIs for last 8 hours
curl "http://localhost:8080/uns-kpi?hours=8"

# Get KPIs for a specific machine
curl "http://localhost:8080/uns-kpi?machine=cnc-01&hours=24"
```

## Architecture Context

```
uns-sim → MQTT → uns-framework → Valkey cache
                                      │
                    ┌─────────────────┼─────────────────┐
                    │                 │                  │
              uns-state          uns-productivity    uns-cache
              (state durations)  (production runs)   uns-log
                    │                 │
                    ▼                 ▼
              ┌─────────────────────────────────┐
              │         PostgreSQL               │
              │  uns_state       uns_productivity │
              │  uns_stoppage    uns_input        │
              └─────────────────────────────────┘
                              │
                              ▼
                    uns-kpi (this function)
                    ← pure read, computes KPIs →
```

## Configuration

| Variable         | Default                                                            | Description                  |
| ---------------- | ------------------------------------------------------------------ | ---------------------------- |
| `FUNCTION_TARGET`| `uns-kpi`                                                          | Function name                |
| `DATABASE_URL`   | `postgres://fnkit:fnkit@fnkit-postgres:5432/fnkit?sslmode=disable` | PostgreSQL connection string |

No Valkey config needed — this function only reads from PostgreSQL.

## Built With

- [fnkit](https://github.com/functionkit/fnkit) — scaffolded with `fnkit go uns-kpi`
- [functions-framework-go](https://github.com/GoogleCloudPlatform/functions-framework-go) — HTTP function framework
- [pgx](https://github.com/jackc/pgx) — PostgreSQL driver
