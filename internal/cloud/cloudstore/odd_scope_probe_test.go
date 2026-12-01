package cloudstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

type oddScopeConnector struct {
	driver.Connector
	chunks, mutations [][]driver.Value
	queries           []string
}

func (c *oddScopeConnector) Connect(context.Context) (driver.Conn, error) {
	return oddScopeConn{fixture: c}, nil
}

type oddScopeConn struct {
	driver.Conn
	fixture *oddScopeConnector
}

func (oddScopeConn) Close() error { return nil }

func (c oddScopeConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if q == "SELECT project FROM cloud_project_controls ORDER BY project" && len(args) == 0 {
		return &oddScopeRows{cols: []string{"project"}, values: [][]driver.Value{{"visible"}}}, nil
	}
	for _, stream := range []struct {
		query, projectColumn string
		columns              []string
		rows                 [][]driver.Value
	}{
		{dashboardChunkStreamQuery, "project_name", []string{"chunk_id", "project_name", "created_by", "created_at", "payload"}, c.fixture.chunks},
		{dashboardMutationStreamQuery, "project", []string{"seq", "project", "entity", "entity_key", "op", "payload", "occurred_at"}, c.fixture.mutations},
	} {
		if q == stream.query && len(args) == 0 {
			c.fixture.queries = append(c.fixture.queries, stream.projectColumn+":all")
			return &oddScopeRows{cols: stream.columns, values: stream.rows}, nil
		}
		byProject := strings.Replace(stream.query, "\n\tORDER BY", "\n\tWHERE "+stream.projectColumn+" = $1\n\tORDER BY", 1)
		if q == byProject && len(args) == 1 {
			c.fixture.queries = append(c.fixture.queries, fmt.Sprintf("%s:%s", stream.projectColumn, args[0].Value))
			var matching [][]driver.Value
			for _, row := range stream.rows {
				if row[1] == args[0].Value {
					matching = append(matching, row)
				}
			}
			return &oddScopeRows{cols: stream.columns, values: matching}, nil
		}
	}
	return nil, fmt.Errorf("unexpected query: %s", q)
}

type oddScopeRows struct {
	cols   []string
	values [][]driver.Value
}

func (r *oddScopeRows) Columns() []string { return r.cols }
func (*oddScopeRows) Close() error        { return nil }
func (r *oddScopeRows) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		return io.EOF
	}
	copy(dest, r.values[0])
	r.values = r.values[1:]
	return nil
}

func oddScopeStore(t *testing.T, fixture *oddScopeConnector, allow []string) *CloudStore {
	t.Helper()
	db := sql.OpenDB(fixture)
	t.Cleanup(func() { _ = db.Close() })
	cs := &CloudStore{db: db}
	cs.SetDashboardAllowedProjects(allow)
	return cs
}

func oddScopeVisibleProject(t *testing.T, cs *CloudStore, wantSessions int) *DashboardScopedStore {
	t.Helper()
	view, err := cs.DashboardStoreForProjects([]string{"visible"})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := view.ListProjects("")
	if want := (DashboardProjectRow{Project: "visible", Sessions: wantSessions}); err != nil || len(rows) != 1 || rows[0] != want {
		t.Fatalf("inventory = %+v, err = %v; want only %+v", rows, err, want)
	}
	return view
}

func TestODDRestrictedHistoryDoesNotPopulateRegisteredProject(t *testing.T) {
	for _, source := range []string{"chunk", "mutation"} {
		t.Run(source, func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				allow    []string
				sessions int
			}{
				{"restricted", []string{"visible"}, 0},
				{"unset", nil, 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					fixture := &oddScopeConnector{}
					if source == "chunk" {
						fixture.chunks = [][]driver.Value{{"fixture", "hidden", "historical", time.Unix(0, 0), []byte(`{"sessions":[{"id":"fixture-session","project":"visible","started_at":"2026-01-01T00:00:00Z"}]}`)}}
					} else {
						fixture.mutations = [][]driver.Value{{int64(1), "hidden", "session", "fixture-session", "upsert", []byte(`{"id":"fixture-session","project":"visible","started_at":"2026-01-01T00:00:00Z"}`), time.Unix(0, 0)}}
					}
					view := oddScopeVisibleProject(t, oddScopeStore(t, fixture, tc.allow), tc.sessions)
					const wantError = "cloudstore: dashboard contributor not found: contributor historical"
					if row, sessions, observations, prompts, err := view.GetContributorDetail("historical"); err == nil || err.Error() != wantError || row != (DashboardContributorRow{}) || len(sessions)+len(observations)+len(prompts) != 0 {
						t.Fatalf("ungranted historical contributor = %+v, %v, %v, %v, %v", row, sessions, observations, prompts, err)
					}
				})
			}
		})
	}
}
