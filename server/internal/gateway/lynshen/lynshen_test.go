package lynshen_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/LynShen-Team/request-monitor/internal/devseed"
	"github.com/LynShen-Team/request-monitor/internal/gateway"
	"github.com/LynShen-Team/request-monitor/internal/gateway/lynshen"
	"github.com/LynShen-Team/request-monitor/internal/testenv"
)

func demo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := devseed.Generate(dir, devseed.Options{Days: 2, PerDay: 5000, Now: testenv.Now, Seed: 11}); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, devseed.GatewayFile)
}

func TestOnDemoFile(t *testing.T) {
	fixture := demo(t)
	check(t, fixture, "sqlite://"+fixture)
}

func TestOnPostgres(t *testing.T) {
	dsn := testenv.PostgresDSN()
	if dsn == "" {
		t.Skip("REQUEST_MONITOR_TEST_PG_DSN is not set")
	}
	fixture := demo(t)
	scoped := testenv.LoadPostgres(t, fixture, dsn)
	adapter := check(t, fixture, scoped)

	// The transaction of every read is READ ONLY: PostgreSQL itself refuses a write.
	ctx := context.Background()
	tx, err := adapter.BeginForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `DELETE FROM request_logs`)
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("a write inside the adapter's transaction was not refused: %v", err)
	}
}

func TestRejectsOtherDSN(t *testing.T) {
	if _, err := lynshen.Open("mysql://u@h/db"); err == nil {
		t.Fatal("a DSN that is not PostgreSQL was accepted")
	}
}

// check compares what the adapter at dsn returns with what the demo file holds.
func check(t *testing.T, fixture, dsn string) *lynshen.Adapter {
	t.Helper()
	ctx := context.Background()
	adapter, err := lynshen.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	source, err := sql.Open("sqlite", "file:"+fixture+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()

	channels, err := adapter.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var restricted []string
	groupOf := map[string]string{}
	for _, c := range channels {
		if strings.HasPrefix(c.ChannelName, "internal") || c.GroupName == "" || c.GroupKey == "" || c.BaseURL == "" {
			t.Errorf("channel %+v: wrong name, group, or base URL", c)
		}
		if c.Restricted {
			restricted = append(restricted, c.ChannelName)
		}
		groupOf[c.ChannelKey] = c.GroupKey
	}
	want := devseed.RestrictedChannelNames()
	sort.Strings(restricted)
	sort.Strings(want)
	if len(channels) != 12 || strings.Join(restricted, ",") != strings.Join(want, ",") {
		t.Fatalf("%d channels, restricted %v, want 12 and %v", len(channels), restricted, want)
	}

	type tally struct{ total, success, failed, gone, refused, rejected, withTTFB, withIP int64 }
	var expected tally
	// A refusal is an error row that names no Provider and has a listed code and HTTP status
	// (spec OS-SL7); the demo has refusals, and failures with the same codes that are not.
	err = source.QueryRow(`SELECT COUNT(*), SUM(status = 'success'), SUM(status = 'error' AND NOT `+refusalSQL+`), SUM(status = 'client_gone'),
SUM(status = 'error' AND `+refusalSQL+`), SUM(provider_id IS NULL), SUM(ttfb_ms IS NOT NULL), SUM(request_ip IS NOT NULL)
FROM request_logs WHERE request_kind IS NULL`).Scan(&expected.total, &expected.success, &expected.failed, &expected.gone, &expected.refused, &expected.rejected, &expected.withTTFB, &expected.withIP)
	if err != nil {
		t.Fatal(err)
	}
	var probes int64
	if err := source.QueryRow(`SELECT COUNT(*) FROM request_logs WHERE request_kind = 'active_probe_connectivity'`).Scan(&probes); err != nil || probes == 0 {
		t.Fatalf("the demo has no probe rows to leave out (%v)", err)
	}

	from, to := testenv.Now.Add(-72*time.Hour), testenv.Now.Add(time.Hour)
	var got tally
	err = adapter.Requests(ctx, from, to, func(r *gateway.Request) error {
		got.total++
		switch r.Status {
		case gateway.StatusSuccess:
			got.success++
		case gateway.StatusError:
			got.failed++
		case gateway.StatusClientGone:
			got.gone++
		case gateway.StatusRefused:
			got.refused++
			if r.Route != nil || r.ErrorCode == "" {
				t.Fatalf("a refusal with route %v and code %q", r.Route, r.ErrorCode)
			}
		}
		if r.Route == nil {
			got.rejected++
		} else if r.Route.GroupKey != groupOf[r.Route.ChannelKey] || r.Route.GroupKey == "" {
			t.Fatalf("request served by %q carries the group %q", r.Route.ChannelKey, r.Route.GroupKey)
		}
		if r.HasTTFB {
			got.withTTFB++
		}
		if r.ClientIP != "" {
			got.withIP++
		}
		if r.Model == "" || r.Start.Before(from) || !r.Start.Before(to) {
			t.Fatalf("request with model %q at %s is outside the range", r.Model, r.Start)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != expected || got.total == 0 || got.gone == 0 || got.refused == 0 || got.rejected <= got.refused {
		t.Fatalf("requests: got %+v, the demo file holds %+v", got, expected)
	}

	// The range is half-open and the aggregate query agrees with the row reader.
	middle := testenv.Now.Add(-20 * time.Hour)
	var first, second, counted int64
	count := func(n *int64) func(*gateway.Request) error {
		return func(*gateway.Request) error { *n++; return nil }
	}
	if err := adapter.Requests(ctx, from, middle, count(&first)); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Requests(ctx, middle, to, count(&second)); err != nil {
		t.Fatal(err)
	}
	var countedRefused int64
	if err := adapter.CountByBucket(ctx, from, to, func(_ int64, _, status string, n int64) error {
		counted += n
		if status == "refused" {
			countedRefused += n
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if first+second != got.total || counted != got.total || countedRefused != got.refused || first == 0 || second == 0 {
		t.Fatalf("two half ranges give %d + %d, the aggregate %d (%d refused), the whole %d (%d refused)", first, second, counted, countedRefused, got.total, got.refused)
	}
	if adapter.HTTPStatusUnavailable() {
		t.Fatal("the adapter gave up error_http_status although the table has it")
	}
	return adapter
}

// refusalSQL is the gateway's own predicate of a user-side refusal, for the demo file.
const refusalSQL = `(COALESCE(provider_id, '') = '' AND (COALESCE(error_code, '') || '/' || COALESCE(error_http_status, 0)) IN (
 'concurrent_request_limit/429', 'plan_key_concurrency/429', 'plan_device_limit/429', 'too_many_large_requests/429',
 'phone_concurrency_limited/429', 'cyber_egg_concurrency_limited/429', 'websocket_connections_exceeded/429',
 'insufficient_balance/402', 'api_key_spend_limit_reached/402', 'org_spend_limit_reached/402', 'plan_quota_exhausted/402',
 'plan_inactive/402', 'model_not_found/404', 'key_cooldown/429', 'cyber_egg_tokens_locked/403'))`

// A gateway database that refuses the column error_http_status (the account may not read it, or
// an older gateway has none): the adapter tells refusals by their code alone and says so.
func TestWithoutHTTPStatus(t *testing.T) {
	fixture := demo(t)
	db, err := sql.Open("sqlite", "file:"+fixture)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE request_logs DROP COLUMN error_http_status`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	ctx := context.Background()
	adapter, err := lynshen.Open("sqlite://" + fixture)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	from, to := testenv.Now.Add(-72*time.Hour), testenv.Now.Add(time.Hour)
	var refused, live, counted int64
	if err := adapter.Requests(ctx, from, to, func(r *gateway.Request) error {
		if r.Status == gateway.StatusRefused {
			refused++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !adapter.HTTPStatusUnavailable() || refused == 0 {
		t.Fatalf("without the column: %d refusals, unavailable=%v", refused, adapter.HTTPStatusUnavailable())
	}
	if err := adapter.LiveRequests(ctx, from, to, func(r *gateway.Request) error {
		if r.Status == gateway.StatusRefused {
			live++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := adapter.CountByBucket(ctx, from, to, func(_ int64, _, status string, n int64) error {
		if status == "refused" {
			counted += n
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// By code alone, the demo's model_not_found/503 rows without a Provider count as refusals too.
	var byCode int64
	source, _ := sql.Open("sqlite", "file:"+fixture+"?mode=ro")
	defer source.Close()
	if err := source.QueryRow(`SELECT COUNT(*) FROM request_logs WHERE request_kind IS NULL AND status = 'error' AND provider_id IS NULL
AND error_code IN ('concurrent_request_limit', 'insufficient_balance', 'model_not_found')`).Scan(&byCode); err != nil {
		t.Fatal(err)
	}
	if refused != byCode || live != byCode || counted != byCode {
		t.Fatalf("refusals by code alone: rows %d, live %d, counted %d, want %d", refused, live, counted, byCode)
	}
}

// A fresh adapter on a database that has the column reads it in the live read too.
func TestLiveRefusals(t *testing.T) {
	fixture := demo(t)
	adapter, err := lynshen.Open("sqlite://" + fixture)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	var refused, upstream404 int64
	if err := adapter.LiveRequests(context.Background(), testenv.Now.Add(-72*time.Hour), testenv.Now.Add(time.Hour), func(r *gateway.Request) error {
		switch {
		case r.Status == gateway.StatusRefused:
			refused++
		case r.Status == gateway.StatusError && r.ErrorCode == "model_not_found" && r.Route != nil:
			upstream404++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if refused == 0 || upstream404 == 0 || adapter.HTTPStatusUnavailable() || adapter.AttemptsUnavailable() {
		t.Fatalf("live: %d refusals, %d upstream model_not_found failures", refused, upstream404)
	}
}
