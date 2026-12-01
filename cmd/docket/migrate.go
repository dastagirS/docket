package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	legacyClaimsMax  = 10000
	legacyParentMax  = 200
	sessionBytesMax  = 100
	migrateItemsText = 20
)

// legacyClaim is one ownership row from the Pi extension's local coordination database.
type legacyClaim struct {
	Project string
	Ticket  int64
	Parent  string
}

type migrateItem struct {
	Project int64  `json:"project,omitempty"`
	Ticket  int64  `json:"ticket"`
	Result  string `json:"result"`
	Owner   string `json:"owner,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type migrateReport struct {
	Source string         `json:"source"`
	Server string         `json:"server"`
	DryRun bool           `json:"dry_run"`
	Counts map[string]int `json:"counts"`
	Items  []migrateItem  `json:"items"`
}

// executeMigrate turns legacy local claims into server-side ticket ownership. The mapping is
// one-way and never overwrites a ticket another session already scoped.
func executeMigrate(arguments []string, output, diagnostics io.Writer) int {
	if len(arguments) == 0 || arguments[0] != "ownership" {
		return emitFailure(diagnostics, errors.New("Use docket migrate ownership [--from FILE] [--dry-run]"))
	}
	flags := flag.NewFlagSet("docket migrate", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	command := apiCommand{method: "GET"}
	registerClientFlags(flags, &command)
	source := legacyClaimsDefault()
	dryRun := flags.Bool("dry-run", false, "Report the migration without writing ownership")
	flags.StringVar(&source, "from", source, "Pi coordination database holding legacy claims")
	if err := flags.Parse(arguments[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			var help strings.Builder
			help.WriteString("Usage: docket migrate ownership [--from FILE] [--dry-run] [options]\n\n")
			flags.SetOutput(&help)
			flags.PrintDefaults()
			if _, err := io.WriteString(output, help.String()); err != nil {
				return emitFailure(diagnostics, &cliFailure{Exit: exitFailure, Code: "output_error", Message: "Cannot write migrate help"})
			}
			return 0
		}
		return emitFailure(diagnostics, errors.New("Invalid migrate flags; use docket migrate ownership --help"))
	}
	if flags.NArg() != 0 {
		return emitFailure(diagnostics, errors.New("Use docket migrate ownership without extra arguments"))
	}
	if command.timeout <= 0 || command.timeout > requestTimeoutMax {
		return emitFailure(diagnostics, errors.New("Timeout must be positive and at most 1m"))
	}
	origin, err := serverOrigin(command.server)
	if err != nil {
		return emitFailure(diagnostics, err)
	}
	claims, err := readLegacyClaims(source)
	if err != nil {
		return emitFailure(diagnostics, err)
	}
	report := migrateReport{Source: source, Server: origin, DryRun: *dryRun, Counts: map[string]int{}, Items: []migrateItem{}}
	for _, claim := range claims {
		report.Items = append(report.Items, migrateClaim(command, origin, claim, *dryRun))
	}
	for _, item := range report.Items {
		report.Counts[item.Result]++
	}
	if interactiveOutput(output, []string{"migrate", "ownership"}) {
		if _, err := io.WriteString(output, migrateSummary(report)); err != nil {
			return emitFailure(diagnostics, &cliFailure{Exit: exitFailure, Code: "output_error", Message: "Cannot write migration report"})
		}
		return 0
	}
	if err := json.NewEncoder(output).Encode(report); err != nil {
		return emitFailure(diagnostics, &cliFailure{Exit: exitFailure, Code: "output_error", Message: "Cannot write migration report"})
	}
	return 0
}

func migrateClaim(command apiCommand, origin string, claim legacyClaim, dryRun bool) migrateItem {
	projectID, claimOrigin, err := legacyProject(claim.Project)
	if err != nil {
		return migrateItem{Ticket: claim.Ticket, Result: "skipped", Reason: "unreadable project reference"}
	}
	item := migrateItem{Project: projectID, Ticket: claim.Ticket}
	if claimOrigin != origin {
		item.Result = "skipped"
		item.Reason = "claim belongs to a different server"
		return item
	}
	owner := "pi/" + claim.Parent
	if !validSessionLabel(owner) {
		item.Result = "skipped"
		item.Reason = "session label does not fit or contains control characters"
		return item
	}
	item.Owner = owner
	path := fmt.Sprintf("/api/projects/%d/tickets/%d", projectID, claim.Ticket)
	ticket, err := command.requestFor(path)
	if err != nil {
		item.Result = "skipped"
		item.Reason = reconcileFailure(err)
		return item
	}
	var current struct {
		Version      int64  `json:"version"`
		OwnerMode    string `json:"owner_mode"`
		OwnerSession string `json:"owner_session"`
	}
	if err := json.Unmarshal(ticket, &current); err != nil || current.Version < 1 {
		item.Result = "skipped"
		item.Reason = "unreadable ticket response"
		return item
	}
	if current.OwnerMode == "scoped" {
		if current.OwnerSession == owner {
			item.Result = "already_scoped"
		} else {
			item.Result = "conflict"
			item.Owner = current.OwnerSession
			item.Reason = "ticket is already scoped to another session"
		}
		return item
	}
	if dryRun {
		item.Result = "planned"
		return item
	}
	change := apiCommand{server: command.server, method: "PATCH", path: path + "/owner", version: current.Version, actor: command.actor, session: command.session, timeout: command.timeout}
	body, err := json.Marshal(map[string]string{"mode": "scoped", "session": owner})
	if err != nil {
		item.Result = "failed"
		item.Reason = "cannot encode ownership change"
		return item
	}
	change.body = body
	change.mediaType = "application/json"
	if _, err := change.requestFor(path + "/owner"); err != nil {
		item.Result = "failed"
		item.Reason = reconcileFailure(err)
		return item
	}
	item.Result = "migrated"
	return item
}

// requestFor runs one API call and returns its JSON object.
func (command apiCommand) requestFor(path string) ([]byte, error) {
	command.path = path
	return command.request()
}

func reconcileFailure(err error) string {
	var failure *cliFailure
	if errors.As(err, &failure) {
		if len(failure.Message) > 160 {
			return failure.Message[:160]
		}
		return failure.Message
	}
	return "request failed"
}

// legacyProject reads the project ID and origin out of a stored project URL.
func legacyProject(reference string) (int64, string, error) {
	parsed, err := url.Parse(reference)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return 0, "", errors.New("invalid project reference")
	}
	rest, found := strings.CutPrefix(parsed.Path, "/projects/")
	if !found || rest == "" || strings.Contains(rest, "/") {
		return 0, "", errors.New("invalid project reference")
	}
	project, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || project <= 0 {
		return 0, "", errors.New("invalid project reference")
	}
	return project, parsed.Scheme + "://" + parsed.Host, nil
}

func validSessionLabel(value string) bool {
	if value == "" || len(value) > sessionBytesMax || !utf8.ValidString(value) || strings.TrimSpace(value) == "" {
		return false
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			return false
		}
	}
	return true
}

// readLegacyClaims reads the Pi coordination database without modifying it.
func readLegacyClaims(source string) ([]legacyClaim, error) {
	if source == "" {
		return nil, errors.New("No legacy claims found. Pass --from with a Pi coordination database, or skip the migration")
	}
	absolute, err := filepath.Abs(source)
	if err != nil {
		return nil, errors.New("Cannot resolve the legacy claims database")
	}
	information, err := os.Stat(absolute)
	if err != nil || !information.Mode().IsRegular() {
		return nil, errors.New("Legacy claims database is missing or not a regular file")
	}
	if strings.ContainsAny(absolute, "?#") {
		return nil, errors.New("Legacy claims path must not contain ? or #")
	}
	database, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(absolute)+"?mode=ro")
	if err != nil {
		return nil, errors.New("Cannot open the legacy claims database read-only")
	}
	defer func() { _ = database.Close() }()
	rows, err := database.Query("SELECT project, ticket, parent FROM claims ORDER BY ticket LIMIT ?", legacyClaimsMax+1)
	if err != nil {
		return nil, errors.New("Cannot read legacy claims; is this a Pi coordination database?")
	}
	defer func() { _ = rows.Close() }()
	claims := []legacyClaim{}
	for rows.Next() {
		var claim legacyClaim
		var ticket int64
		if err := rows.Scan(&claim.Project, &ticket, &claim.Parent); err != nil {
			return nil, errors.New("Cannot read legacy claims")
		}
		if ticket <= 0 || len(claim.Parent) > legacyParentMax {
			continue
		}
		claim.Ticket = ticket
		claims = append(claims, claim)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.New("Cannot read legacy claims")
	}
	if len(claims) > legacyClaimsMax {
		return nil, errors.New("Legacy claims exceed the 10,000-row migration bound")
	}
	return claims, nil
}

func legacyClaimsDefault() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	candidate := filepath.Join(home, ".pi", "agent", "extensions", "docket", "docket", "coordination.sqlite")
	if information, err := os.Stat(candidate); err != nil || !information.Mode().IsRegular() {
		return ""
	}
	return candidate
}

func migrateSummary(report migrateReport) string {
	var summary strings.Builder
	action := "Migrated"
	if report.DryRun {
		action = "Would migrate"
	}
	fmt.Fprintf(&summary, "%s %d claims from %s to %s\n", action, report.Counts["migrated"]+report.Counts["planned"], report.Source, report.Server)
	for _, result := range []string{"migrated", "planned", "already_scoped", "conflict", "skipped", "failed"} {
		if count := report.Counts[result]; count > 0 {
			fmt.Fprintf(&summary, "  %s: %d\n", result, count)
		}
	}
	shown := 0
	for _, item := range report.Items {
		if item.Result == "migrated" || item.Result == "planned" {
			continue
		}
		if shown == migrateItemsText {
			fmt.Fprintf(&summary, "  … %d more\n", len(report.Items)-shown)
			break
		}
		reason := item.Reason
		if item.Owner != "" && item.Result == "conflict" {
			reason = fmt.Sprintf("%s (%s)", reason, item.Owner)
		}
		fmt.Fprintf(&summary, "  %s #%d: %s\n", item.Result, item.Ticket, reason)
		shown++
	}
	return summary.String()
}
