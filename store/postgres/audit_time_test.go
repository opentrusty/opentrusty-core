// Copyright 2026 The OpenTrusty Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package postgres

import (
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opentrusty/opentrusty-core/audit"
)

var auditTestZones = []string{"UTC", "America/Los_Angeles", "Asia/Shanghai"}

func TestAuditRepositoryTimezones(t *testing.T) {
	if strings.TrimSpace(os.Getenv("TEST_DB_HOST")) == "" || strings.TrimSpace(os.Getenv("TEST_DB_PORT")) == "" {
		t.Skip("set TEST_DB_HOST and TEST_DB_PORT for an isolated PostgreSQL test database")
	}

	const childZoneEnv = "OPENTRUSTY_TEST_AUDIT_CHILD_ZONE"
	processZone := os.Getenv(childZoneEnv)
	if processZone == "" {
		for _, zone := range auditTestZones {
			t.Run(zone, func(t *testing.T) {
				// SetupTestDB clears the fixture database. Run each process in turn.
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAuditRepositoryTimezones$", "-test.v")
				cmd.Env = append(os.Environ(), "TZ="+zone, childZoneEnv+"="+zone)
				output, err := cmd.CombinedOutput()
				t.Logf("process TZ=%s\n%s", zone, output)
				if err != nil {
					t.Fatalf("audit checks in child process: %v", err)
				}
			})
		}
		return
	}

	if got := time.Now().Location().String(); got != processZone {
		t.Fatalf("process location = %s, want %s", got, processZone)
	}
	t.Logf("process location = %s", processZone)

	for _, databaseZone := range auditTestZones {
		t.Run(databaseZone, func(t *testing.T) {
			t.Run("log", func(t *testing.T) {
				db := auditDBInZone(t, databaseZone)
				testAuditWrites(t, db)
			})
			t.Run("list", func(t *testing.T) {
				for _, window := range []struct {
					name  string
					start time.Time
				}{
					{"winter_year_boundary", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
					{"summer_day_boundary", time.Date(2026, 7, 1, 23, 30, 0, 0, time.UTC)},
				} {
					t.Run(window.name, func(t *testing.T) {
						db := auditDBInZone(t, databaseZone)
						seedAuditWindow(t, db, window.name)
						// Reconstruct the signed query's Unix seconds in this process location.
						start := time.Unix(window.start.Unix(), 0)
						end := time.Unix(window.start.Add(time.Hour).Unix(), 0)
						if start.Location() != time.Local || end.Location() != time.Local {
							t.Fatal("signed-window timestamps did not use the process location")
						}
						t.Logf("declared window [%s, %s], %s process bounds [%s, %s]",
							window.start, window.start.Add(time.Hour), processZone, start, end)
						testAuditFilters(t, NewAuditRepository(db), start, end)
					})
				}
			})
		})
	}
}

func auditDBInZone(t *testing.T, zone string) *DB {
	t.Helper()
	base, cleanup := SetupTestDB(t)
	t.Cleanup(cleanup)

	cfg := base.Pool().Config()
	// Apply the startup zone to every connection, including replacement connections.
	cfg.ConnConfig.RuntimeParams["timezone"] = zone
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open audit test pool: %v", err)
	}
	t.Cleanup(pool.Close)

	// Hold both connections while checking their server settings.
	for backend := 1; backend <= 2; backend++ {
		conn, err := pool.Acquire(t.Context())
		if err != nil {
			t.Fatalf("acquire audit test connection: %v", err)
		}
		defer conn.Release()

		var actual string
		if err := conn.QueryRow(t.Context(), "SHOW TimeZone").Scan(&actual); err != nil {
			t.Fatalf("read audit connection time zone: %v", err)
		}
		if actual != zone {
			t.Fatalf("SHOW TimeZone = %s, want %s", actual, zone)
		}
		t.Logf("backend %d (PID %d): SHOW TimeZone = %s", backend, conn.Conn().PgConn().PID(), actual)
	}
	return &DB{pool: pool}
}

func testAuditWrites(t *testing.T, db *DB) {
	t.Helper()
	repo := NewAuditRepository(db)
	for _, zone := range auditTestZones {
		location, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		for _, sample := range []struct {
			name    string
			instant time.Time
		}{
			{"winter_year_boundary", time.Date(2026, 1, 1, 0, 15, 0, 123456000, time.UTC)},
			{"summer_day_boundary", time.Date(2026, 7, 1, 18, 15, 0, 654321000, time.UTC)},
		} {
			t.Run(zone+"/"+sample.name, func(t *testing.T) {
				event := auditWriteFixture(t.Name(), sample.instant.In(location))
				want := auditWriteFixture(t.Name(), sample.instant.In(location))
				if err := repo.Log(t.Context(), event); err != nil {
					t.Fatalf("persist audit event: %v", err)
				}
				if !reflect.DeepEqual(event, want) || event.Timestamp != want.Timestamp {
					t.Error("Log changed the caller's event, metadata or timestamp location")
				}
				stored, listed := readAuditWrite(t, db, repo, want)
				if !stored.Equal(sample.instant) || !listed.Equal(sample.instant) {
					t.Errorf("persisted audit timestamp: SQL AT TIME ZONE UTC = %s, List = %s, want %s",
						stored, listed, sample.instant)
				}
			})
		}
	}

	t.Run("repository_logger_default_timestamp", func(t *testing.T) {
		event := auditWriteFixture(t.Name(), time.Time{})
		want := auditWriteFixture(t.Name(), time.Time{})
		logger := audit.NewRepositoryLogger(repo)
		before := time.Now().UTC().Truncate(time.Microsecond)
		logger.Log(t.Context(), event)
		after := time.Now().UTC()
		if !reflect.DeepEqual(event, want) || event.Timestamp != want.Timestamp {
			t.Error("RepositoryLogger.Log changed the caller's event, metadata or timestamp location")
		}
		stored, listed := readAuditWrite(t, db, repo, want)
		if stored.Before(before) || stored.After(after) || !listed.Equal(stored) {
			t.Errorf("RepositoryLogger timestamp: SQL AT TIME ZONE UTC = %s, List = %s, want the same instant within [%s, %s]",
				stored, listed, before, after)
		}
	})

	t.Run("direct_repository_zero_timestamp", func(t *testing.T) {
		event := auditWriteFixture(t.Name(), time.Time{})
		want := auditWriteFixture(t.Name(), time.Time{})
		if err := repo.Log(t.Context(), event); err != nil {
			t.Fatalf("persist zero audit timestamp: %v", err)
		}
		if !reflect.DeepEqual(event, want) || event.Timestamp != want.Timestamp {
			t.Error("Log changed the caller's zero-timestamp event")
		}
		stored, listed := readAuditWrite(t, db, repo, want)
		if !stored.Equal(want.Timestamp) || !listed.Equal(want.Timestamp) {
			t.Errorf("direct Log zero timestamp: SQL AT TIME ZONE UTC = %s, List = %s, want %s",
				stored, listed, want.Timestamp)
		}
	})
}

func auditWriteFixture(marker string, timestamp time.Time) audit.Event {
	return audit.Event{
		Type:      audit.TypeLoginSuccess,
		ActorID:   marker,
		Resource:  audit.ResourceUser,
		TargetID:  marker,
		Metadata:  map[string]any{"fixture": map[string]any{"marker": marker}},
		Timestamp: timestamp,
	}
}

func readAuditWrite(t *testing.T, db *DB, repo *AuditRepository, event audit.Event) (time.Time, time.Time) {
	t.Helper()
	var id string
	var stored time.Time
	err := db.Pool().QueryRow(t.Context(), `
		SELECT id, created_at AT TIME ZONE 'UTC'
		FROM audit_events WHERE target_id = $1
	`, event.TargetID).Scan(&id, &stored)
	if err != nil {
		t.Fatalf("read audit event %q by SQL: %v", event.TargetID, err)
	}
	events, total, err := repo.List(t.Context(), audit.Filter{ActorID: &event.ActorID, Limit: 2})
	if err != nil {
		t.Fatalf("list persisted audit event %q: %v", event.TargetID, err)
	}
	if total != 1 || len(events) != 1 || events[0].ID != id {
		t.Fatalf("list persisted audit event %q: got %d rows/%d total, want exactly ID %s", event.TargetID, len(events), total, id)
	}
	if !reflect.DeepEqual(events[0].Metadata, event.Metadata) {
		t.Errorf("stored audit metadata = %v, want %v", events[0].Metadata, event.Metadata)
	}
	t.Logf("event %s: SQL UTC instant=%s, List timestamp=%s", id, stored.UTC(), events[0].Timestamp)
	return stored, events[0].Timestamp
}

func seedAuditWindow(t *testing.T, db *DB, window string) {
	t.Helper()
	// Use UTC wall-clock literals and fixed IDs independently of Repository.Log and Go time arguments.
	// The outside events also expose the uncorrected query's positive and negative offsets.
	_, err := db.Pool().Exec(t.Context(), `
		WITH windows (name, start_at, before_offset) AS (VALUES
			('winter_year_boundary', TIMESTAMP '2026-01-01 00:00:00', INTERVAL '-7 hours -30 minutes'),
			('summer_day_boundary', TIMESTAMP '2026-07-01 23:30:00', INTERVAL '-6 hours -30 minutes')
		)
		INSERT INTO audit_events (id, tenant_id, actor_id, type, resource, created_at)
		SELECT fixture.id::uuid, fixture.tenant_id, fixture.actor_id, fixture.type, 'user', windows.start_at + fixture.delta
		FROM windows
		CROSS JOIN LATERAL (VALUES
			('00000000-0000-0000-0000-000000000001', 'tenant-a', 'actor-a', 'login_success', windows.before_offset),
			('00000000-0000-0000-0000-000000000002', 'tenant-a', 'actor-a', 'login_success', INTERVAL '0 seconds'),
			('00000000-0000-0000-0000-000000000003', 'tenant-a', 'actor-b', 'login_failed', INTERVAL '30 minutes'),
			('00000000-0000-0000-0000-000000000004', 'tenant-a', 'actor-a', 'login_failed', INTERVAL '1 hour'),
			('00000000-0000-0000-0000-000000000005', 'tenant-a', 'actor-a', 'login_success', INTERVAL '8 hours 30 minutes'),
			('00000000-0000-0000-0000-000000000006', 'tenant-b', 'actor-b', 'login_success', INTERVAL '45 minutes'),
			('00000000-0000-0000-0000-000000000007', NULL, 'actor-a', 'login_success', INTERVAL '40 minutes')
		) AS fixture(id, tenant_id, actor_id, type, delta)
		WHERE windows.name = $1
	`, window)
	if err != nil {
		t.Fatalf("seed UTC audit window: %v", err)
	}
}

func testAuditFilters(t *testing.T, repo *AuditRepository, start, end time.Time) {
	t.Helper()
	const (
		beforeID   = "00000000-0000-0000-0000-000000000001"
		startID    = "00000000-0000-0000-0000-000000000002"
		insideID   = "00000000-0000-0000-0000-000000000003"
		endID      = "00000000-0000-0000-0000-000000000004"
		afterID    = "00000000-0000-0000-0000-000000000005"
		otherID    = "00000000-0000-0000-0000-000000000006"
		platformID = "00000000-0000-0000-0000-000000000007"
	)
	tenant, other, platform := "tenant-a", "tenant-b", ""
	actor, eventType := "actor-a", audit.TypeLoginFailed
	originalStart, originalEnd := start, end
	for _, tt := range []struct {
		name   string
		filter audit.Filter
		ids    []string
		total  int
	}{
		{"inclusive_window", audit.Filter{TenantID: &tenant, StartDate: &start, EndDate: &end, Limit: 20}, []string{endID, insideID, startID}, 3},
		{"start_only", audit.Filter{TenantID: &tenant, StartDate: &start, Limit: 20}, []string{afterID, endID, insideID, startID}, 4},
		{"end_only", audit.Filter{TenantID: &tenant, EndDate: &end, Limit: 20}, []string{endID, insideID, startID, beforeID}, 4},
		{"no_bounds", audit.Filter{Limit: 20}, []string{afterID, endID, otherID, platformID, insideID, startID, beforeID}, 7},
		{"closed_single_instant", audit.Filter{TenantID: &tenant, StartDate: &start, EndDate: &start, Limit: 20}, []string{startID}, 1},
		{"other_tenant", audit.Filter{TenantID: &other, StartDate: &start, EndDate: &end, Limit: 20}, []string{otherID}, 1},
		{"nil_tenant", audit.Filter{StartDate: &start, EndDate: &end, Limit: 20}, []string{endID, otherID, platformID, insideID, startID}, 5},
		{"platform_only", audit.Filter{TenantID: &platform, StartDate: &start, EndDate: &end, Limit: 20}, []string{platformID}, 1},
		{"actor", audit.Filter{TenantID: &tenant, ActorID: &actor, StartDate: &start, EndDate: &end, Limit: 20}, []string{endID, startID}, 2},
		{"type", audit.Filter{TenantID: &tenant, Type: &eventType, StartDate: &start, EndDate: &end, Limit: 20}, []string{endID, insideID}, 2},
		{"actor_and_type", audit.Filter{TenantID: &tenant, ActorID: &actor, Type: &eventType, StartDate: &start, EndDate: &end, Limit: 20}, []string{endID}, 1},
		{"first_page", audit.Filter{TenantID: &tenant, StartDate: &start, EndDate: &end, Limit: 2}, []string{endID, insideID}, 3},
		{"second_page", audit.Filter{TenantID: &tenant, StartDate: &start, EndDate: &end, Limit: 2, Offset: 2}, []string{startID}, 3},
		{"after_last_page", audit.Filter{TenantID: &tenant, StartDate: &start, EndDate: &end, Limit: 2, Offset: 4}, nil, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			filter := tt.filter
			events, total, err := repo.List(t.Context(), filter)
			if filter != tt.filter || start != originalStart || end != originalEnd ||
				tenant != "tenant-a" || other != "tenant-b" || platform != "" ||
				actor != "actor-a" || eventType != audit.TypeLoginFailed {
				t.Error("List changed the caller's filter, pointed values or time locations")
			}
			if err != nil {
				t.Fatalf("list audit events: %v", err)
			}

			var ids []string
			for _, event := range events {
				ids = append(ids, event.ID)
			}
			if !slices.Equal(ids, tt.ids) || total != tt.total {
				t.Errorf("audit List IDs = %v, total = %d, want IDs %v and total %d", ids, total, tt.ids, tt.total)
			}
		})
	}
}
