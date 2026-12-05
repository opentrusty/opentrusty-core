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
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opentrusty/opentrusty-core/session"
)

var sessionTestZones = []string{"UTC", "America/Los_Angeles", "Asia/Shanghai"}

const sessionTestUser = "00000000-0000-0000-0000-000000000100"

func TestSessionTimestampPersistence(t *testing.T) {
	base := prepareSessionTestDB(t)
	samples := []struct {
		name    string
		created time.Time
	}{
		{"winter_year_boundary", time.Date(2026, 1, 1, 0, 15, 0, 123456000, time.UTC)},
		{"summer_day_boundary", time.Date(2026, 7, 1, 18, 15, 0, 654321000, time.UTC)},
	}

	for _, databaseZone := range sessionTestZones {
		t.Run(databaseZone, func(t *testing.T) {
			db := sessionDBInZone(t, base, databaseZone)
			repo := NewSessionRepository(db)
			for _, inputZone := range sessionTestZones {
				location, err := time.LoadLocation(inputZone)
				if err != nil {
					t.Fatal(err)
				}
				for _, sample := range samples {
					t.Run(inputZone+"/"+sample.name, func(t *testing.T) {
						sess := session.Session{
							ID:         databaseZone + "/" + inputZone + "/" + sample.name,
							UserID:     sessionTestUser,
							Namespace:  "admin",
							CreatedAt:  sample.created.In(location),
							ExpiresAt:  sample.created.Add(time.Hour).In(location),
							LastSeenAt: sample.created.Add(time.Minute).In(location),
						}
						input := sess
						if err := repo.Create(t.Context(), &sess); err != nil {
							t.Fatalf("create session: %v", err)
						}
						if sess != input {
							t.Error("Create mutated the supplied session")
						}
						checkSessionTimestamps(t, db, repo, input)

						sess = input
						sess.LastSeenAt = sess.LastSeenAt.Add(time.Minute)
						input = sess
						if err := repo.Update(t.Context(), &sess); err != nil {
							t.Fatalf("update session: %v", err)
						}
						if sess != input {
							t.Error("Update mutated the supplied session")
						}
						checkSessionTimestamps(t, db, repo, input)
					})
				}
			}
		})
	}
}

func TestSessionLifecycleTimezones(t *testing.T) {
	const childZoneEnv = "OPENTRUSTY_TEST_SESSION_CHILD_ZONE"
	processZone := os.Getenv(childZoneEnv)
	if processZone == "" {
		for _, zone := range sessionTestZones {
			t.Run(zone, func(t *testing.T) {
				// Run serially because SetupTestDB clears the integration database.
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSessionLifecycleTimezones$", "-test.v")
				cmd.Env = append(os.Environ(), "TZ="+zone, childZoneEnv+"="+zone)
				output, err := cmd.CombinedOutput()
				t.Logf("process TZ=%s\n%s", zone, output)
				if err != nil {
					t.Fatalf("lifecycle checks in child process: %v", err)
				}
			})
		}
		return
	}

	now := time.Now()
	_, offset := now.Zone()
	if got := now.Location().String(); got != processZone {
		t.Fatalf("process time location = %s, want %s", got, processZone)
	}
	t.Logf("process time location=%s offset_seconds=%d", processZone, offset)

	base := prepareSessionTestDB(t)
	for _, databaseZone := range sessionTestZones {
		t.Run(databaseZone, func(t *testing.T) {
			db := sessionDBInZone(t, base, databaseZone)
			repo := NewSessionRepository(db)
			svc := session.NewService(repo, time.Hour, 30*time.Minute)

			t.Run("create_and_get", func(t *testing.T) {
				before := time.Now()
				created, err := svc.Create(t.Context(), nil, sessionTestUser, "", "", "admin")
				after := time.Now()
				if err != nil {
					t.Fatalf("service Create: %v", err)
				}
				stored, err := repo.Get(t.Context(), created.ID)
				if err != nil {
					t.Fatalf("repository Get: %v", err)
				}
				checkSessionTimeWindow(t, "one-hour expiry", stored.ExpiresAt, before.Add(time.Hour), after.Add(time.Hour))
				checkSessionTimeWindow(t, "new session activity", stored.LastSeenAt, before, after)
				if _, err := svc.Get(t.Context(), created.ID); err != nil {
					t.Errorf("service Get rejected a new one-hour session: %v", err)
				}
			})

			t.Run("refresh", func(t *testing.T) {
				now := time.Now().UTC().Truncate(time.Microsecond)
				id := databaseZone + "/refresh"
				// Seed valid UTC clocks so this independently detects a regression in Update.
				insertUTCSession(t, db, id, now.Add(time.Hour), now.Add(-10*time.Minute), now.Add(-5*time.Minute))
				original, err := svc.Get(t.Context(), id)
				if err != nil {
					t.Fatalf("service Get before Refresh: %v", err)
				}
				before := time.Now()
				err = svc.Refresh(t.Context(), id)
				after := time.Now()
				if err != nil {
					t.Fatalf("service Refresh: %v", err)
				}
				stored, err := repo.Get(t.Context(), id)
				if err != nil {
					t.Fatalf("repository Get after Refresh: %v", err)
				}
				checkSessionTimeWindow(t, "refreshed activity", stored.LastSeenAt, before, after)
				if !stored.CreatedAt.Equal(original.CreatedAt) || !stored.ExpiresAt.Equal(original.ExpiresAt) {
					t.Error("Refresh changed creation or expiration time")
				}
				if _, err := svc.Get(t.Context(), id); err != nil {
					t.Errorf("service Get rejected refreshed session: %v", err)
				}
			})

			t.Run("expiration_and_idle", func(t *testing.T) {
				now := time.Now().Truncate(time.Microsecond)
				for _, tt := range []struct {
					name      string
					expiry    time.Duration
					activity  time.Duration
					wantError error
				}{
					{"expired", -15 * time.Minute, -20 * time.Minute, session.ErrSessionExpired},
					{"idle_only", time.Hour, -time.Hour, session.ErrSessionExpired},
					{"recent", time.Hour, -5 * time.Minute, nil},
				} {
					t.Run(tt.name, func(t *testing.T) {
						sess := &session.Session{
							ID:         databaseZone + "/" + tt.name,
							UserID:     sessionTestUser,
							Namespace:  "admin",
							CreatedAt:  now.Add(-2 * time.Hour),
							ExpiresAt:  now.Add(tt.expiry),
							LastSeenAt: now.Add(tt.activity),
						}
						if err := repo.Create(t.Context(), sess); err != nil {
							t.Fatalf("create session: %v", err)
						}
						_, err := svc.Get(t.Context(), sess.ID)
						if !errors.Is(err, tt.wantError) {
							t.Errorf("service Get error = %v, want %v", err, tt.wantError)
						}
					})
				}
			})

			t.Run("cleanup", func(t *testing.T) {
				now := time.Now().UTC().Truncate(time.Microsecond)
				expired := databaseZone + "/cleanup_expired"
				future := databaseZone + "/cleanup_future"
				insertUTCSession(t, db, expired, now.Add(-15*time.Minute), now.Add(-time.Hour), now.Add(-30*time.Minute))
				insertUTCSession(t, db, future, now.Add(15*time.Minute), now.Add(-time.Hour), now.Add(-time.Minute))
				if err := svc.CleanupExpired(t.Context()); err != nil {
					t.Fatalf("service CleanupExpired: %v", err)
				}
				if _, err := repo.Get(t.Context(), expired); !errors.Is(err, session.ErrSessionNotFound) {
					t.Errorf("expired UTC row after cleanup: got %v, want %v", err, session.ErrSessionNotFound)
				}
				if _, err := repo.Get(t.Context(), future); err != nil {
					t.Errorf("future UTC row lost after cleanup: %v", err)
				}
			})
		})
	}
}

func prepareSessionTestDB(t *testing.T) *DB {
	t.Helper()
	base, cleanup := SetupTestDB(t)
	t.Cleanup(cleanup)
	_, err := base.Pool().Exec(t.Context(), "INSERT INTO users (id, email_hash) VALUES ($1, $2)", sessionTestUser, strings.Repeat("0", 64))
	if err != nil {
		t.Fatalf("seed session test user: %v", err)
	}
	return base
}

func sessionDBInZone(t *testing.T, base *DB, zone string) *DB {
	t.Helper()
	// A startup parameter applies to every connection in the pool.
	cfg := base.Pool().Config()
	cfg.ConnConfig.RuntimeParams["timezone"] = zone
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open timezone test pool: %v", err)
	}
	t.Cleanup(pool.Close)

	var actual string
	if err := pool.QueryRow(t.Context(), "SHOW TimeZone").Scan(&actual); err != nil {
		t.Fatalf("read connection timezone: %v", err)
	}
	if actual != zone {
		t.Fatalf("SHOW TimeZone = %s, want %s", actual, zone)
	}
	t.Logf("SHOW TimeZone = %s", actual)
	return &DB{pool: pool}
}

func checkSessionTimestamps(t *testing.T, db *DB, repo *SessionRepository, want session.Session) {
	t.Helper()
	got, err := repo.Get(t.Context(), want.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	var expiresAt, createdAt, lastSeenAt time.Time
	err = db.Pool().QueryRow(t.Context(), `
		SELECT expires_at AT TIME ZONE 'UTC', created_at AT TIME ZONE 'UTC', last_seen_at AT TIME ZONE 'UTC'
		FROM sessions WHERE id = $1
	`, want.ID).Scan(&expiresAt, &createdAt, &lastSeenAt)
	if err != nil {
		t.Fatalf("read session timestamps as UTC instants: %v", err)
	}
	for _, field := range []struct {
		name  string
		want  time.Time
		read  time.Time
		inSQL time.Time
	}{
		{"expires_at", want.ExpiresAt, got.ExpiresAt, expiresAt},
		{"created_at", want.CreatedAt, got.CreatedAt, createdAt},
		{"last_seen_at", want.LastSeenAt, got.LastSeenAt, lastSeenAt},
	} {
		if !field.read.Equal(field.want) || !field.inSQL.Equal(field.want) {
			t.Errorf("%s: repository %s, SQL AT TIME ZONE UTC %s, want instant %s", field.name, field.read, field.inSQL, field.want)
		}
	}
}

func checkSessionTimeWindow(t *testing.T, field string, got, before, after time.Time) {
	t.Helper()
	if got.Before(before.Truncate(time.Microsecond)) || got.After(after) {
		t.Errorf("%s = %s, outside real time window [%s, %s]", field, got, before, after)
	}
}

func insertUTCSession(t *testing.T, db *DB, id string, expiresAt, createdAt, lastSeenAt time.Time) {
	t.Helper()
	_, err := db.Pool().Exec(t.Context(), `
		INSERT INTO sessions (id, user_id, ip_address, user_agent, namespace, expires_at, created_at, last_seen_at)
		VALUES ($1, $2, '', '', 'admin',
			$3::timestamptz AT TIME ZONE 'UTC', $4::timestamptz AT TIME ZONE 'UTC', $5::timestamptz AT TIME ZONE 'UTC')
	`, id, sessionTestUser, expiresAt, createdAt, lastSeenAt)
	if err != nil {
		t.Fatalf("seed UTC session: %v", err)
	}
}
