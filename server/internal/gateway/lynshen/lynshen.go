// Package lynshen reads a LynShen gateway: the tables request_logs, monoize_providers, and
// monoize_groups of its PostgreSQL database. It issues SELECT statements only, each inside a
// read-only transaction.
package lynshen

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/LynShen-Team/request-monitor/internal/gateway"
)

// Adapter implements gateway.Adapter for LynShen.
type Adapter struct {
	db *sql.DB
	// postgres is false only for the SQLite fixture used by tests and by `request-monitor devseed`.
	postgres bool

	mu     sync.Mutex
	groups map[string]string // provider id -> group id, refreshed by Channels
	// grouped is set once Channels has filled groups in this run (spec OS-SL6).
	grouped atomic.Bool

	// noAttempts is set when the database refused to extract the failed attempts.
	noAttempts atomic.Bool
	// noHTTPStatus is set when the database refused the column error_http_status; refusals are
	// then told by their error code alone (spec OS-SL7).
	noHTTPStatus atomic.Bool
}

// Open connects to the gateway database. dsn is `postgres://…` (or `postgresql://…`) in every
// real deployment. `sqlite://<path>` opens a fixture file that has the same three tables; it
// exists for tests and local demos, because LynShen itself runs on PostgreSQL only.
func Open(dsn string) (*Adapter, error) {
	a := &Adapter{groups: map[string]string{}}
	var err error
	switch {
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		a.postgres = true
		a.db, err = sql.Open("pgx", dsn)
	case strings.HasPrefix(dsn, "sqlite://"):
		a.db, err = sql.Open("sqlite", "file:"+strings.TrimPrefix(dsn, "sqlite://")+"?mode=ro&_pragma=busy_timeout(5000)")
	default:
		return nil, fmt.Errorf("lynshen: the gateway DSN must start with postgres:// or postgresql://")
	}
	if err != nil {
		return nil, fmt.Errorf("lynshen: open: %w", err)
	}
	a.db.SetMaxOpenConns(2)
	a.db.SetConnMaxIdleTime(5 * time.Minute)
	return a, nil
}

func (a *Adapter) Kind() string { return "lynshen" }

func (a *Adapter) Capabilities() gateway.Capabilities {
	// Live mode is the replay of finished requests until the gateway has a live outlet (OS-B2b).
	return gateway.Capabilities{Live: "replayed", Origin: true, Errors: true, DurationPrecisionMs: 1}
}

func (a *Adapter) Close() error { return a.db.Close() }

// begin opens a read-only transaction. On PostgreSQL the server itself then refuses any write,
// whatever the privileges of the account, and a statement may run for at most 60 s.
func (a *Adapter) begin(ctx context.Context) (*sql.Tx, error) {
	if !a.postgres {
		return a.db.BeginTx(ctx, nil)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '60s'"); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// bind turns `?` placeholders into `$1`, `$2`, … for PostgreSQL.
func (a *Adapter) bind(query string) string {
	if !a.postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

const channelsQuery = `
SELECT p.id, p.group_id, COALESCE(g.name, ''), p.public_name, p.channel_public_name,
       p.channel_base_url, COALESCE(g.account_class, '')
FROM monoize_providers p
LEFT JOIN monoize_groups g ON g.id = p.group_id`

// Channels lists every Provider with its Group. A Provider row embeds its Channel
// (request-logs.spec.md RL-MIG-2), so one Provider is one Group · Channel pair.
func (a *Adapter) Channels(ctx context.Context) ([]gateway.Channel, error) {
	tx, err := a.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("lynshen: channels: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, channelsQuery)
	if err != nil {
		return nil, fmt.Errorf("lynshen: channels: %w", err)
	}
	defer rows.Close()
	var out []gateway.Channel
	groups := map[string]string{}
	for rows.Next() {
		var id, groupID, groupName, publicName, channelPublicName, baseURL, class string
		if err := rows.Scan(&id, &groupID, &groupName, &publicName, &channelPublicName, &baseURL, &class); err != nil {
			return nil, fmt.Errorf("lynshen: channels: %w", err)
		}
		groups[id] = groupID
		out = append(out, gateway.Channel{
			GroupKey:    groupID,
			GroupName:   firstNonEmpty(groupName, "-"),
			ChannelKey:  id,
			ChannelName: firstNonEmpty(publicName, channelPublicName, "-"),
			BaseURL:     baseURL,
			// groups-registry.spec.md GR-E1: the class is standard, enterprise, private, or agent.
			// Only standard and enterprise Groups show their Channels to everyone; an unknown or
			// missing class is restricted.
			Restricted: class != "standard" && class != "enterprise",
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lynshen: channels: %w", err)
	}
	a.mu.Lock()
	a.groups = groups
	a.mu.Unlock()
	a.grouped.Store(true)
	return out, nil
}

// The row is written when the request ends, but created_at_unix_ms is the time it began
// (request-logs.spec.md RL1c-1). Health probes of the gateway itself are left out (RL-API15).
// Legacy rows without created_at_unix_ms are not read.
const requestColumns = `rl.created_at_unix_ms, COALESCE(rl.request_ip, ''), rl.model, COALESCE(rl.provider_id, ''), rl.status,
       rl.ttfb_ms, rl.duration_ms, COALESCE(rl.error_code, '')`

// httpStatusColumn is the HTTP status of a failed request, which tells a refusal of the gateway
// from an upstream answer with the same error code (spec OS-SL7). Without it the adapter reads 0.
const (
	httpStatusColumn = `, COALESCE(CAST(rl.error_http_status AS BIGINT), 0)`
	noHTTPStatus     = `, 0`
)

// userSideRefusals are the (error_code, HTTP status) pairs of the requests the gateway refuses
// before any upstream attempt because the caller hit a limit of its own. It is the gateway's
// list (request-outcome.spec.md RO-2 of the LynShen gateway) together with the cyber-egg lock that
// the gateway's release check treats the same way. A row is a refusal only when it also names
// no Provider: an upstream that answers with one of these codes is a failure (spec OS-SL7).
var userSideRefusals = map[string]int64{
	// Concurrency caps.
	"concurrent_request_limit":       429,
	"plan_key_concurrency":           429,
	"plan_device_limit":              429,
	"too_many_large_requests":        429,
	"phone_concurrency_limited":      429,
	"cyber_egg_concurrency_limited":  429,
	"websocket_connections_exceeded": 429,
	// Balance, quota, and spend limits.
	"insufficient_balance":        402,
	"api_key_spend_limit_reached": 402,
	"org_spend_limit_reached":     402,
	"plan_quota_exhausted":        402,
	"plan_inactive":               402,
	// A model that no Group of the caller serves.
	"model_not_found": 404,
	// A key that the gateway cooled down after many refusals.
	"key_cooldown": 429,
	// Cyber-egg tokens of a player without real spend.
	"cyber_egg_tokens_locked": 403,
}

// classify turns a row's status into a terminal state; ok is false for a state that is not
// terminal. An error row is a refusal when it names no Provider and its code and HTTP status
// are listed; httpStatus is 0 when the adapter cannot read it, and the code alone decides then.
func classify(status, provider, code string, httpStatus int64, haveHTTPStatus bool) (gateway.Status, bool) {
	switch status {
	case "success":
		return gateway.StatusSuccess, true
	case "client_gone":
		return gateway.StatusClientGone, true
	case "error":
		if want, listed := userSideRefusals[code]; listed && provider == "" && (!haveHTTPStatus || httpStatus == want) {
			return gateway.StatusRefused, true
		}
		return gateway.StatusError, true
	}
	// "pending" is never persisted (RL1a); any other value is not a terminal state.
	return 0, false
}

// columnRefused reports whether a statement failed because the database refused a column: the
// account may not read it (PostgreSQL 42501), or the table has no such column (42703, or the
// SQLite fixture of an older demo).
func columnRefused(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "42501" || pgErr.Code == "42703"
	}
	return err != nil && strings.Contains(err.Error(), "no such column")
}

// HTTPStatusUnavailable reports whether the adapter tells refusals by their error code alone,
// because the database refused the column error_http_status.
func (a *Adapter) HTTPStatusUnavailable() bool { return a.noHTTPStatus.Load() }

func statusColumn(withStatus bool) string {
	if withStatus {
		return httpStatusColumn
	}
	return noHTTPStatus
}

const requestFilter = `
FROM request_logs rl
WHERE rl.created_at_unix_ms >= ? AND rl.created_at_unix_ms < ?
  AND (rl.request_kind IS NULL OR rl.request_kind <> 'active_probe_connectivity')`

// The failed attempts of a request as "provider|duration_ms" joined by commas. The database
// extracts these two fields itself, so the error text of an attempt never leaves it (spec
// OS-SL3a).
const attemptsPostgres = `COALESCE((SELECT string_agg(COALESCE(t.e->>'provider_id', '') || '|' || COALESCE(t.e->>'duration_ms', ''), ',' ORDER BY t.ord)
  FROM jsonb_array_elements(CASE WHEN jsonb_typeof(rl.tried_providers_json::jsonb) = 'array' THEN rl.tried_providers_json::jsonb ELSE '[]'::jsonb END) WITH ORDINALITY AS t(e, ord)
  WHERE COALESCE(t.e->>'outcome', '') <> 'served'), '')`

const attemptsSQLite = `COALESCE((SELECT group_concat(COALESCE(json_extract(j.value, '$.provider_id'), '') || '|' || COALESCE(json_extract(j.value, '$.duration_ms'), ''), ',')
  FROM json_each(COALESCE(rl.tried_providers_json, '[]')) AS j
  WHERE COALESCE(json_extract(j.value, '$.outcome'), '') <> 'served'), '')`

func (a *Adapter) Requests(ctx context.Context, from, to time.Time, fn func(*gateway.Request) error) error {
	return a.withStatusColumn(fn, func(withStatus bool, counted func(*gateway.Request) error) error {
		return a.read(ctx, "SELECT "+requestColumns+statusColumn(withStatus)+requestFilter, false, withStatus, from, to, counted)
	})
}

// withStatusColumn runs a read with the column error_http_status unless the database refused it
// before; when the database refuses it now, before the read delivered a row, it runs the read
// once more without it and does without it from then on (spec OS-SL7).
func (a *Adapter) withStatusColumn(fn func(*gateway.Request) error, read func(withStatus bool, counted func(*gateway.Request) error) error) error {
	delivered := false
	counted := func(r *gateway.Request) error {
		delivered = true
		return fn(r)
	}
	withStatus := !a.noHTTPStatus.Load()
	err := read(withStatus, counted)
	if withStatus && !delivered && columnRefused(err) {
		a.noHTTPStatus.Store(true)
		err = read(false, counted)
	}
	return err
}

// LiveRequests reads the same requests with the row identity and the failed attempts. When the
// database refuses the statement that extracts the attempts, it reads without them from then on
// (spec OS-SL3a); fn may then be called a second time for rows it already received.
func (a *Adapter) LiveRequests(ctx context.Context, from, to time.Time, fn func(*gateway.Request) error) error {
	var callbackErr error
	wrapped := func(r *gateway.Request) error {
		if err := fn(r); err != nil {
			callbackErr = err
			return err
		}
		return nil
	}
	return a.withStatusColumn(wrapped, func(withStatus bool, counted func(*gateway.Request) error) error {
		columns := requestColumns + statusColumn(withStatus) + ", rl.id, "
		if !a.noAttempts.Load() {
			attempts := attemptsSQLite
			if a.postgres {
				attempts = attemptsPostgres
			}
			err := a.read(ctx, "SELECT "+columns+attempts+requestFilter, true, withStatus, from, to, counted)
			// A refused status column is handled by withStatusColumn, before the attempts are given up.
			if err == nil || callbackErr != nil || ctx.Err() != nil || (withStatus && columnRefused(err)) {
				return err
			}
			a.noAttempts.Store(true)
		}
		return a.read(ctx, "SELECT "+columns+"''"+requestFilter, true, withStatus, from, to, counted)
	})
}

// AttemptsUnavailable reports whether the live read had to give up the failed attempts.
func (a *Adapter) AttemptsUnavailable() bool { return a.noAttempts.Load() }

func (a *Adapter) read(ctx context.Context, query string, live, haveHTTPStatus bool, from, to time.Time, fn func(*gateway.Request) error) error {
	// A request names its Provider only; its Group comes from the Channel list. Without that list a
	// read right after a start would give every request an empty Group key (spec OS-SL6).
	if !a.grouped.Load() {
		if _, err := a.Channels(ctx); err != nil {
			return fmt.Errorf("lynshen: requests: %w", err)
		}
	}
	a.mu.Lock()
	groups := a.groups
	a.mu.Unlock()
	tx, err := a.begin(ctx)
	if err != nil {
		return fmt.Errorf("lynshen: requests: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, a.bind(query), from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return fmt.Errorf("lynshen: requests: %w", err)
	}
	defer rows.Close()
	var req gateway.Request
	var route gateway.RouteRef
	var attempts []gateway.Attempt
	for rows.Next() {
		var startMs, httpStatus int64
		var ip, model, provider, status, errorCode, id, tried string
		var ttfb, duration sql.NullInt64
		targets := []any{&startMs, &ip, &model, &provider, &status, &ttfb, &duration, &errorCode, &httpStatus}
		if live {
			targets = append(targets, &id, &tried)
		}
		if err := rows.Scan(targets...); err != nil {
			return fmt.Errorf("lynshen: requests: %w", err)
		}
		req = gateway.Request{Start: time.UnixMilli(startMs), ClientIP: ip, Model: model, ErrorCode: errorCode, ID: id}
		terminal, ok := classify(status, provider, errorCode, httpStatus, haveHTTPStatus)
		if !ok {
			continue
		}
		req.Status = terminal
		if provider != "" {
			route = gateway.RouteRef{GroupKey: groups[provider], ChannelKey: provider}
			req.Route = &route
		}
		if ttfb.Valid && ttfb.Int64 >= 0 {
			req.TTFBMs, req.HasTTFB = ttfb.Int64, true
		}
		if duration.Valid && duration.Int64 >= 0 {
			req.DurationMs = duration.Int64
		}
		if tried != "" {
			attempts = attempts[:0]
			for _, part := range strings.Split(tried, ",") {
				key, ms, _ := strings.Cut(part, "|")
				if key == "" {
					continue
				}
				attempt := gateway.Attempt{Route: gateway.RouteRef{GroupKey: groups[key], ChannelKey: key}}
				if n, err := strconv.ParseInt(ms, 10, 64); err == nil && n > 0 {
					attempt.DurationMs = n
				}
				attempts = append(attempts, attempt)
			}
			req.Attempts = attempts
		}
		if err := fn(&req); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("lynshen: requests: %w", err)
	}
	return nil
}

// CountByBucket returns, straight from the gateway, the number of requests per 5-minute bucket,
// Provider, and status in [from, to). The reconcile command compares it with the service's own
// rollups.
func (a *Adapter) CountByBucket(ctx context.Context, from, to time.Time, fn func(bucket int64, provider, status string, n int64) error) error {
	withStatus := !a.noHTTPStatus.Load()
	delivered := false
	err := a.count(ctx, withStatus, from, to, func(bucket int64, provider, status string, n int64) error {
		delivered = true
		return fn(bucket, provider, status, n)
	})
	if withStatus && !delivered && columnRefused(err) {
		a.noHTTPStatus.Store(true)
		err = a.count(ctx, false, from, to, fn)
	}
	return err
}

func (a *Adapter) count(ctx context.Context, withStatus bool, from, to time.Time, fn func(bucket int64, provider, status string, n int64) error) error {
	tx, err := a.begin(ctx)
	if err != nil {
		return fmt.Errorf("lynshen: count: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Error rows are counted per code as well, so that refusals are told apart as the row reader
	// tells them (spec OS-SL7).
	query := `
SELECT rl.created_at_unix_ms / 300000, COALESCE(rl.provider_id, ''), rl.status,
       CASE WHEN rl.status = 'error' THEN COALESCE(rl.error_code, '') ELSE '' END` + statusColumn(withStatus) + `, COUNT(*)` + requestFilter + `
GROUP BY 1, 2, 3, 4, 5`
	rows, err := tx.QueryContext(ctx, a.bind(query), from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return fmt.Errorf("lynshen: count: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var bucket, httpStatus, n int64
		var provider, status, code string
		if err := rows.Scan(&bucket, &provider, &status, &code, &httpStatus, &n); err != nil {
			return fmt.Errorf("lynshen: count: %w", err)
		}
		if terminal, ok := classify(status, provider, code, httpStatus, withStatus); ok && terminal == gateway.StatusRefused {
			status = "refused"
		}
		if err := fn(bucket, provider, status, n); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("lynshen: count: %w", err)
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
