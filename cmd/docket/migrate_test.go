package main

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func legacyFixture(t *testing.T, rows [][3]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "coordination.sqlite")
	database, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := database.Exec(`CREATE TABLE claims(project TEXT NOT NULL, ticket INTEGER NOT NULL, parent TEXT NOT NULL, generation TEXT NOT NULL, PRIMARY KEY(project,ticket));`); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if _, err := database.Exec("INSERT INTO claims VALUES(?,?,?,?)", row[0], row[1], row[2], "generation"); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestLegacyClaimsAreReadWithoutWriting(t *testing.T) {
	path := legacyFixture(t, [][3]string{
		{"http://127.0.0.1:7331/projects/3", "12", "session-alpha"},
		{"http://127.0.0.1:7331/projects/3", "0", "bad-ticket"},
		{"not a url", "13", "session-beta"},
	})
	claims, err := readLegacyClaims(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) != 2 {
		t.Fatalf("non-positive tickets must be dropped: %+v", claims)
	}
	project, origin, err := legacyProject(claims[0].Project)
	if err != nil || project != 3 || origin != "http://127.0.0.1:7331" {
		t.Fatalf("project parse: %d %q %v", project, origin, err)
	}
	if _, _, err := legacyProject(claims[1].Project); err == nil {
		t.Fatal("an unreadable project reference must be rejected")
	}
	if _, err := readLegacyClaims(filepath.Join(t.TempDir(), "missing.sqlite")); err == nil {
		t.Fatal("a missing database must fail closed")
	}
}

func TestMigrateReportSeparatesOutcomes(t *testing.T) {
	report := migrateReport{Source: "/tmp/coordination.sqlite", Server: "http://127.0.0.1:7331", Counts: map[string]int{"migrated": 2, "conflict": 1, "already_scoped": 1}, Items: []migrateItem{
		{Project: 3, Ticket: 12, Result: "migrated", Owner: "pi/a"},
		{Project: 3, Ticket: 13, Result: "migrated", Owner: "pi/a"},
		{Project: 3, Ticket: 14, Result: "already_scoped", Owner: "pi/a"},
		{Project: 3, Ticket: 15, Result: "conflict", Owner: "pi/other", Reason: "ticket is already scoped to another session"},
	}}
	summary := migrateSummary(report)
	for _, expected := range []string{"Migrated 2 claims", "conflict #15: ticket is already scoped to another session (pi/other)", "already_scoped: 1"} {
		if !strings.Contains(summary, expected) {
			t.Fatalf("summary missing %q:\n%s", expected, summary)
		}
	}
	dry := migrateReport{Source: "/tmp/x.sqlite", DryRun: true, Counts: map[string]int{"planned": 1}, Items: []migrateItem{{Ticket: 4, Result: "planned"}}}
	if !strings.Contains(migrateSummary(dry), "Would migrate 1 claims") {
		t.Fatal("dry runs must not claim to have written anything")
	}
}

func TestMigrateSessionLabelBound(t *testing.T) {
	for _, value := range []string{"pi/alpha", "ui/1234", strings.Repeat("a", sessionBytesMax)} {
		if !validSessionLabel(value) {
			t.Fatalf("label rejected: %q", value)
		}
	}
	for _, value := range []string{"", "   ", strings.Repeat("a", sessionBytesMax+1), "bad\nlabel", "bad\x00label"} {
		if validSessionLabel(value) {
			t.Fatalf("label accepted: %q", value)
		}
	}
}

func TestMigrateRequiresOwnershipSubcommand(t *testing.T) {
	var output, diagnostics strings.Builder
	if code := execute([]string{"migrate"}, strings.NewReader(""), &output, &diagnostics); code != exitUsage {
		t.Fatalf("bare migrate must fail with usage, got %d", code)
	}
	if !strings.Contains(diagnostics.String(), "docket migrate ownership") {
		t.Fatalf("usage guidance missing: %s", diagnostics.String())
	}
}
